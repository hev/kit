// Package license verifies hev kit Pro license tokens and exposes local
// entitlement.
//
// A license is a PASETO v4.public token: an Ed25519 signature over a JSON
// claims payload, with a JSON footer naming the signing key id ("kid"). Use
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
	"strings"
	"time"
)

const header = "v4.public."
const maxTokenSize = 64 << 10

// Errors returned by verification. Match them with [errors.Is]. A token
// signed with a hev layer key id returns a [*WrongProductKidError] instead.
var (
	ErrMissingToken     = errors.New("missing Kit license token")
	ErrInvalidToken     = errors.New("invalid Kit license token")
	ErrUntrustedKey     = errors.New("untrusted Kit license key id")
	ErrInvalidSignature = errors.New("invalid Kit license signature")
	ErrInvalidClaims    = errors.New("invalid Kit license claims")
	ErrWrongProduct     = errors.New("license product must be kit")
	ErrExpired          = errors.New("Kit license has expired")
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

// Production returns the keys hev kit trusts for released licenses.
func Production() KeySet {
	return KeySet{keys: map[string][32]byte{
		"hk-2026a": {0x9a, 0x2b, 0x06, 0x97, 0xfe, 0xcf, 0x69, 0x12, 0xb7, 0x22, 0xa8, 0x0f, 0x17, 0x66, 0x7b, 0xbe, 0x19, 0xfb, 0xcd, 0xf2, 0x26, 0x73, 0x05, 0x88, 0x0f, 0x66, 0xfb, 0x9e, 0x58, 0xf7, 0x85, 0x0d},
	}}
}

// Development returns the production keys plus the public development key
// "hk-test-dev". HEV_LICENSE_TEST_PUBLIC_KEY_B64, a standard base64 Ed25519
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
	set.keys["hk-test-dev"] = key
	return set
}

// Claims is the verified payload of a hev kit license.
type Claims struct {
	Product  string            `json:"product"`
	Subject  string            `json:"sub"`
	Tier     string            `json:"tier"`
	JTI      string            `json:"jti,omitempty"`
	Features []string          `json:"features"`
	Limits   map[string]uint64 `json:"limits"`
	IssuedAt time.Time         `json:"iat"`
	Expires  time.Time         `json:"exp"`
}

// WrongProductKidError reports a token signed with a hev layer key id
// ("hl-*"), which hev kit does not accept.
type WrongProductKidError struct{}

func (*WrongProductKidError) Error() string {
	return "license token uses hev layer key id hl-*; hev kit pro requires a hev kit license (HEV_LICENSE)"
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
// a key in production trust, and names product "kit". It does not check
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
// a key in set, and names product "kit". It does not check expiry, so the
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
	if strings.HasPrefix(keyID.Kid, "hl-") {
		return Claims{}, &WrongProductKidError{}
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
	if claims.Product != "kit" {
		return Claims{}, ErrWrongProduct
	}
	return claims, nil
}
