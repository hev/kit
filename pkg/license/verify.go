// Package license verifies hev kit Pro license tokens and exposes local
// entitlement.
//
// A license is a PASETO v4.public token: an Ed25519 signature over a JSON
// claims payload, with a JSON footer naming the signing key id ("kid"). Kit
// and hev layer share one license ceremony key, "hl-2026a", so a single
// token can carry both products. A token grants Kit Pro when "kit" is one of
// its claimed features; the "product" claim is not consulted. Use
// [Verify] or [VerifyAt] to check a token against the production trust set,
// or build a [KeySet] with [NewKeySet] to verify against other keys, such as
// ephemeral keys in tests.
//
// [KeySet.Verify] checks the signature and the claims but not expiry, so a
// caller can apply its own grace policy with [Evaluate]. [KeySet.VerifyAt]
// also rejects a token whose expiry is before the given time.
package license

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
)

const header = "v4.public."
const maxTokenSize = 64 << 10

// KitFeature is the claimed feature that grants Kit Pro.
const KitFeature = "kit"

// Errors returned by verification. Match them with [errors.Is].
//
// [ErrMissingKitFeature] means the token is genuine and well formed but does
// not grant Kit, such as a hev layer only license. [ErrWrongProduct] is the
// same error under its earlier name, so callers matching either still work.
var (
	ErrMissingToken      = errors.New("missing Kit license token")
	ErrInvalidToken      = errors.New("invalid Kit license token")
	ErrUntrustedKey      = errors.New("untrusted Kit license key id")
	ErrInvalidSignature  = errors.New("invalid Kit license signature")
	ErrInvalidClaims     = errors.New("invalid Kit license claims")
	ErrMissingKitFeature = errors.New("license does not include the kit feature")
	ErrExpired           = errors.New("Kit license has expired")

	// Deprecated: use [ErrMissingKitFeature]. It is the same error value.
	ErrWrongProduct = ErrMissingKitFeature
)

// KeySet is the set of trusted Ed25519 public keys, indexed by key id. The
// zero value trusts no key.
type KeySet struct {
	keys map[string][ed25519.PublicKeySize]byte
}

// NewKeySet returns a KeySet trusting exactly the given public keys. The map
// is copied, so later changes to it do not affect the set.
func NewKeySet(keys map[string][ed25519.PublicKeySize]byte) KeySet {
	return KeySet{keys: maps.Clone(keys)}
}

// Production returns the keys hev kit trusts for released licenses: the
// shared hev layer and kit ceremony key "hl-2026a".
func Production() KeySet {
	return KeySet{keys: map[string][32]byte{
		"hl-2026a": {0x5a, 0x05, 0x06, 0xc7, 0x1f, 0x54, 0x85, 0x56, 0xab, 0xe8, 0x88, 0x59, 0x26, 0xd2, 0xda, 0x80, 0x2b, 0x89, 0xb6, 0x06, 0xd0, 0xe0, 0x03, 0x83, 0x8e, 0x50, 0x29, 0x40, 0x95, 0xa3, 0x96, 0x55},
	}}
}

// Development returns the production keys plus the public development key
// "test-dev", the same key id hev layer uses for test licenses.
// HEV_LICENSE_TEST_PUBLIC_KEY_B64, a standard base64 Ed25519
// public key, replaces the development key; it never changes production keys.
func Development() KeySet {
	set := Production()
	key := [32]byte{59, 106, 39, 188, 206, 182, 164, 45, 98, 163, 168, 208, 42, 111, 13, 115, 101, 50, 21, 119, 29, 226, 67, 166, 58, 192, 72, 161, 139, 89, 218, 41}
	if override := os.Getenv("HEV_LICENSE_TEST_PUBLIC_KEY_B64"); override != "" {
		data, err := base64.StdEncoding.DecodeString(override)
		if err != nil || len(data) != len(key) {
			return set
		}
		copy(key[:], data)
	}
	set.keys["test-dev"] = key
	return set
}

// Claims is the verified payload of a hev kit license. Product is optional
// and informational; [Claims.HasFeature] with [KitFeature] decides Kit Pro.
type Claims struct {
	Product  string            `json:"product,omitempty"`
	Subject  string            `json:"sub"`
	Tier     string            `json:"tier"`
	JTI      string            `json:"jti,omitempty"`
	Features []string          `json:"features"`
	Limits   map[string]uint64 `json:"limits"`
	IssuedAt time.Time         `json:"iat"`
	Expires  time.Time         `json:"exp"`
}

// HasFeature reports whether the claims grant the named feature.
func (c Claims) HasFeature(name string) bool {
	return slices.Contains(c.Features, name)
}

func pae(pieces ...[]byte) []byte {
	out := binary.LittleEndian.AppendUint64(nil, uint64(len(pieces)))
	for _, piece := range pieces {
		out = binary.LittleEndian.AppendUint64(out, uint64(len(piece)))
		out = append(out, piece...)
	}
	return out
}

// Verify returns the claims of token when the token is well formed, signed by
// a key in production trust, and grants the "kit" feature. It does not check
// expiry; see [VerifyAt].
func Verify(token string) (Claims, error) {
	return Production().Verify(token)
}

// VerifyAt is [Verify] that also returns [ErrExpired] when now is after the
// token's expiry.
func VerifyAt(token string, now time.Time) (Claims, error) {
	return Production().VerifyAt(token, now)
}

// VerifyAt is [KeySet.Verify] that also returns [ErrExpired] when now is
// after the token's expiry. The expiry instant itself is still valid.
func (set KeySet) VerifyAt(token string, now time.Time) (Claims, error) {
	claims, err := set.Verify(token)
	if err != nil {
		return Claims{}, err
	}
	if now.After(claims.Expires) {
		return Claims{}, ErrExpired
	}
	return claims, nil
}

// Verify returns the claims of token when the token is well formed, signed by
// a key in set, and grants the "kit" feature ([ErrMissingKitFeature]
// otherwise). It does not check expiry, so the
// caller can apply a grace period with [Evaluate].
func (set KeySet) Verify(token string) (Claims, error) {
	invalid := ErrInvalidToken
	if strings.TrimSpace(token) == "" {
		return Claims{}, ErrMissingToken
	}
	if len(token) > maxTokenSize || !strings.HasPrefix(token, header) || strings.ContainsAny(token, "\r\n") {
		return Claims{}, invalid
	}
	bodyPart, footerPart, ok := strings.Cut(token[len(header):], ".")
	if !ok {
		return Claims{}, invalid
	}
	encoding := base64.RawURLEncoding.Strict()
	body, err := encoding.DecodeString(bodyPart)
	if err != nil || len(body) <= ed25519.SignatureSize {
		return Claims{}, invalid
	}
	footer, err := encoding.DecodeString(footerPart)
	var keyID struct {
		Kid string `json:"kid"`
	}
	if err != nil || json.Unmarshal(footer, &keyID) != nil || keyID.Kid == "" {
		return Claims{}, invalid
	}
	key, trusted := set.keys[keyID.Kid]
	if !trusted {
		return Claims{}, ErrUntrustedKey
	}
	payload, signature := body[:len(body)-ed25519.SignatureSize], body[len(body)-ed25519.SignatureSize:]
	if !ed25519.Verify(key[:], pae([]byte(header), payload, footer, nil), signature) {
		return Claims{}, ErrInvalidSignature
	}
	var claims Claims
	if json.Unmarshal(payload, &claims) != nil || claims.Expires.IsZero() || claims.IssuedAt.IsZero() || claims.Tier == "" || claims.Subject == "" {
		return Claims{}, ErrInvalidClaims
	}
	if !claims.HasFeature(KitFeature) {
		return Claims{}, ErrMissingKitFeature
	}
	return claims, nil
}
