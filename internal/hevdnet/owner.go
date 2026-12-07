package hevdnet

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/internal/platformops"
)

// Owner keys are the revocable credential class for the host owner's
// authority over hevd. A caller presenting one (X-Hev-Owner) is served the
// owner actions in dispatch.HEVDOwnerAction exactly as the owner's
// unrestricted SSH key would be: the target runs the same `hev dispatch rpc`.
//
// The target keeps only each key's SHA-256, in OwnerKeysPath (mode 0600, in
// a 0700 directory beside config.toml), and reads that file on every
// request, so a revoked or rotated key is refused on its next use. Tokens
// are returned once, by IssueOwnerKey and RotateOwnerKey, and are never
// stored, logged or quoted in an error.

// OwnerTokenPrefix marks an owner key; a grant credential is "hevg_".
const OwnerTokenPrefix = "hevo_"

// MaxOwnerKeys bounds the key file. Each caller (laptop, mini, ...) needs one.
const MaxOwnerKeys = 32

// ValidOwnerToken reports whether s has the shape IssueOwnerKey makes:
// "hevo_" and 43 base64url characters (32 random bytes).
func ValidOwnerToken(s string) bool {
	rest, ok := strings.CutPrefix(s, OwnerTokenPrefix)
	if !ok || len(rest) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(rest)
	return err == nil
}

// OwnerTokenHash is the stored form of an owner key.
func OwnerTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// OwnerKey is one stored key: a caller label and the key's hash.
type OwnerKey struct {
	Label   string    `json:"label"`
	SHA256  string    `json:"sha256"`
	Created time.Time `json:"created"`
}

// OwnerKeyInfo is an owner key without its hash, for listing.
type OwnerKeyInfo struct {
	Label   string    `json:"label"`
	Created time.Time `json:"created"`
}

type ownerKeyFile struct {
	Version int        `json:"version"`
	Keys    []OwnerKey `json:"keys"`
}

// OwnerKeysPath is where the target keeps owner key hashes.
func OwnerKeysPath(configPath string) string {
	if configPath == "" {
		configPath = ConfigPath()
	}
	return filepath.Join(filepath.Dir(configPath), "hevd", "owner-keys.json")
}

var ownerKeysMu sync.Mutex

var errOwnerUnknown = errors.New("owner key unknown or revoked")

func readOwnerKeys(p string) (ownerKeyFile, error) {
	var f ownerKeyFile
	if _, err := os.Lstat(p); os.IsNotExist(err) {
		return f, nil
	}
	if err := privateFile(p); err != nil {
		return f, fmt.Errorf("owner key file: %w", err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return f, errors.New("owner key file unreadable")
	}
	if len(b) > 64<<10 {
		return f, errors.New("owner key file too large")
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, errors.New("owner key file unreadable")
	}
	return f, nil
}

func writeOwnerKeys(p string, f ownerKeyFile) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return errors.New("cannot create hevd state directory")
	}
	f.Version = 1
	sort.Slice(f.Keys, func(i, j int) bool { return f.Keys[i].Label < f.Keys[j].Label })
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := platformops.WriteFileAtomic(p, b, 0o600); err != nil {
		return errors.New("cannot write owner key file")
	}
	return nil
}

func newOwnerToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return OwnerTokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// IssueOwnerKey adds a key for a new caller label and returns its token
// once. A label that already has a key is refused: rotate it instead.
func IssueOwnerKey(configPath, label string) (string, error) {
	return setOwnerKey(configPath, label, false)
}

// RotateOwnerKey replaces label's key. The old token is refused from the
// moment the file is written.
func RotateOwnerKey(configPath, label string) (string, error) {
	return setOwnerKey(configPath, label, true)
}

func setOwnerKey(configPath, label string, rotate bool) (string, error) {
	if !ValidHostName(label) {
		return "", fmt.Errorf("invalid owner key label %q", label)
	}
	ownerKeysMu.Lock()
	defer ownerKeysMu.Unlock()
	p := OwnerKeysPath(configPath)
	f, err := readOwnerKeys(p)
	if err != nil {
		return "", err
	}
	idx := -1
	for i, k := range f.Keys {
		if k.Label == label {
			idx = i
		}
	}
	switch {
	case rotate && idx < 0:
		return "", fmt.Errorf("no owner key %s; issue one first", label)
	case !rotate && idx >= 0:
		return "", fmt.Errorf("owner key %s exists; rotate or revoke it", label)
	case !rotate && len(f.Keys) >= MaxOwnerKeys:
		return "", fmt.Errorf("at most %d owner keys; revoke one first", MaxOwnerKeys)
	}
	token, err := newOwnerToken()
	if err != nil {
		return "", err
	}
	k := OwnerKey{Label: label, SHA256: OwnerTokenHash(token), Created: time.Now().UTC().Truncate(time.Second)}
	if idx >= 0 {
		f.Keys[idx] = k
	} else {
		f.Keys = append(f.Keys, k)
	}
	if err := writeOwnerKeys(p, f); err != nil {
		return "", err
	}
	return token, nil
}

// RevokeOwnerKey removes label's key.
func RevokeOwnerKey(configPath, label string) error {
	if !ValidHostName(label) {
		return fmt.Errorf("invalid owner key label %q", label)
	}
	ownerKeysMu.Lock()
	defer ownerKeysMu.Unlock()
	p := OwnerKeysPath(configPath)
	f, err := readOwnerKeys(p)
	if err != nil {
		return err
	}
	kept := f.Keys[:0]
	found := false
	for _, k := range f.Keys {
		if k.Label == label {
			found = true
			continue
		}
		kept = append(kept, k)
	}
	if !found {
		return fmt.Errorf("no owner key %s", label)
	}
	f.Keys = kept
	return writeOwnerKeys(p, f)
}

// ListOwnerKeys lists labels and creation times, never hashes.
func ListOwnerKeys(configPath string) ([]OwnerKeyInfo, error) {
	f, err := readOwnerKeys(OwnerKeysPath(configPath))
	if err != nil {
		return nil, err
	}
	out := []OwnerKeyInfo{}
	for _, k := range f.Keys {
		out = append(out, OwnerKeyInfo{Label: k.Label, Created: k.Created})
	}
	return out, nil
}

// AuthenticateOwner returns the stored key whose hash matches token. It
// reads the key file on every call, so revocation and rotation take effect
// immediately. Every failure is the same error, which names no secret.
func AuthenticateOwner(configPath, token string) (OwnerKey, error) {
	if !ValidOwnerToken(token) {
		return OwnerKey{}, errOwnerUnknown
	}
	f, err := readOwnerKeys(OwnerKeysPath(configPath))
	if err != nil {
		return OwnerKey{}, errOwnerUnknown
	}
	want := []byte(OwnerTokenHash(token))
	var match OwnerKey
	found := false
	for _, k := range f.Keys {
		// Compare against every key so timing says nothing about position.
		if subtle.ConstantTimeCompare([]byte(k.SHA256), want) == 1 && ValidHostName(k.Label) {
			match, found = k, true
		}
	}
	if !found {
		return OwnerKey{}, errOwnerUnknown
	}
	return match, nil
}
