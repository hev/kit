// Package nodes manages paste-based SSH invitations using host-owned plain files.
package nodes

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
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/hev/kit/internal/platformops"
	"golang.org/x/crypto/ssh"
)

type Invite struct {
	Version     int       `json:"version"`
	Token       string    `json:"token"`
	Name        string    `json:"name"`
	Address     string    `json:"address"`
	User        string    `json:"user"`
	HostKey     string    `json:"host_key"`
	Fingerprint string    `json:"fingerprint"`
	OS          string    `json:"os"`
	Expires     time.Time `json:"expires"`
}
type Request struct {
	Invite Invite `json:"invite"`
	Key    string `json:"key"`
}
type Access struct {
	SeparatorPrefix string    `json:"separator_prefix,omitempty"`
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Key             string    `json:"key"`
	Path            string    `json:"path"`
	Line            string    `json:"line"`
	Added           time.Time `json:"added"`
	LastUsed        time.Time `json:"last_used"`
	// Allow lists extra capabilities; absent (older grants) allows none.
	Allow []string `json:"allow,omitempty"`
	// HEVDTokenSHA256 is the hash of the grant's hevd credential, if one was
	// issued (MintHEVD). The token itself is never stored.
	HEVDTokenSHA256 string `json:"hevd_token_sha256,omitempty"`
}

// Capabilities a grant may carry beyond the default restricted RPC surface.
var Capabilities = []string{"repos"}

func (a Access) Allows(capability string) bool { return slices.Contains(a.Allow, capability) }

func validCapabilities(allow []string) ([]string, error) {
	out := []string{}
	for _, c := range allow {
		if !slices.Contains(Capabilities, c) {
			return nil, fmt.Errorf("unknown capability %q (known: %s)", c, strings.Join(Capabilities, ", "))
		}
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out, nil
}

type Store struct{ Dir string }

func Default() Store {
	h, _ := os.UserHomeDir()
	return Store{filepath.Join(h, ".config", "hev", "nodes")}
}
func ValidName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
func atom(s string) bool {
	return s != "" && !strings.ContainsAny(s, " \t\r\n\x00\"'\\;") && !strings.HasPrefix(s, "-")
}
func Encode(v any) (string, error) {
	b, e := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b), e
}
func Decode(code string, v any) error {
	if len(code) > 32768 {
		return fmt.Errorf("code too large")
	}
	b, e := base64.RawURLEncoding.DecodeString(code)
	if e != nil {
		return e
	}
	return json.Unmarshal(b, v)
}
func publicKey(s string) (string, string, error) {
	k, _, opts, rest, e := ssh.ParseAuthorizedKey([]byte(s))
	if e != nil {
		return "", "", e
	}
	if len(opts) != 0 || len(strings.TrimSpace(string(rest))) != 0 {
		return "", "", fmt.Errorf("expected one public key without options")
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))), ssh.FingerprintSHA256(k), nil
}

// lock serializes store writers with an OS file lock (flock, LockFileEx) on
// nodes.lock. The OS releases it when the holder exits, so a killed command,
// including an enrollment sshd cut off, leaves no stale lock behind.
func (s Store) lock() (func(), error) {
	if e := os.MkdirAll(s.Dir, 0700); e != nil {
		return nil, e
	}
	unlock, e := platformops.LockPath(filepath.Join(s.Dir, "nodes.lock"), true)
	if platformops.IsLockBusy(e) {
		return nil, fmt.Errorf("nodes busy: another hev cluster command is running")
	}
	if e != nil {
		return nil, fmt.Errorf("lock %s: %w", filepath.Join(s.Dir, "nodes.lock"), e)
	}
	return unlock, nil
}

// save replaces p durably: it writes and fsyncs a sibling, renames it over p
// and syncs the directory, so a crash leaves either the old or the new
// record, never a partial one, and a returned save survives power loss.
func save(p string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return platformops.WriteFileAtomic(p, b, 0600)
}
func read(p string, v any) error {
	b, e := os.ReadFile(p)
	if e != nil {
		return e
	}
	return json.Unmarshal(b, v)
}
func (s Store) Invite(i Invite, ttl time.Duration) (string, error) {
	if !ValidName(i.Name) || !atom(i.Address) || !atom(i.User) || strings.Contains(i.Address, "@") {
		return "", fmt.Errorf("invalid name, address or SSH user")
	}
	if ttl <= 0 || ttl > 24*time.Hour {
		return "", fmt.Errorf("expiry must be between zero and 24h")
	}
	k, fp, e := publicKey(i.HostKey)
	if e != nil {
		return "", e
	}
	i.HostKey = k
	i.Fingerprint = fp
	i.Version = 1
	i.OS = runtime.GOOS
	i.Expires = time.Now().Add(ttl)
	b := make([]byte, 32)
	if _, e = rand.Read(b); e != nil {
		return "", e
	}
	i.Token = hex.EncodeToString(b)
	unlock, e := s.lock()
	if e != nil {
		return "", e
	}
	defer unlock()
	if e = save(filepath.Join(s.Dir, "invite-"+i.Token+".json"), i); e != nil {
		return "", e
	}
	return Encode(i)
}
func ValidateInvite(i Invite, now time.Time) error {
	if (i.Version != 1 && i.Version != 2) || len(i.Token) != 64 || !ValidName(i.Name) || !atom(i.Address) || !atom(i.User) || strings.Contains(i.Address, "@") {
		return fmt.Errorf("invalid invitation")
	}
	if _, e := hex.DecodeString(i.Token); e != nil {
		return e
	}
	if !now.Before(i.Expires) {
		return fmt.Errorf("invitation expired")
	}
	k, fp, e := publicKey(i.HostKey)
	if e != nil {
		return e
	}
	if k != i.HostKey || fp != i.Fingerprint {
		return fmt.Errorf("host fingerprint mismatch")
	}
	if i.OS != "windows" && i.OS != "linux" && i.OS != "darwin" {
		return fmt.Errorf("unsupported host OS")
	}
	return nil
}
func AuthorizedPath(goos, home, programData string, admin bool) string {
	if goos == "windows" && admin {
		return strings.TrimRight(programData, "/\\") + "/ssh/administrators_authorized_keys"
	}
	if goos == "windows" {
		return filepath.Join(home, ".ssh", "authorized_keys")
	}
	return path.Join(home, ".ssh", "authorized_keys")
}

// ACLArgs uses well-known SIDs so localized Windows installations work.
func ACLArgs(path, username string, admin bool) []string {
	grants := []string{"*S-1-5-18:F"}
	if admin {
		grants = append(grants, "*S-1-5-32-544:F")
	} else {
		grants = append(grants, username+":F")
	}
	a := []string{path, "/inheritance:r", "/grant:r"}
	return append(a, grants...)
}
func KeyLine(goos, exe, id, key string) (string, error) {
	if !ValidName(id) || strings.ContainsAny(exe, "\r\n\x00\"'`$%!&|<>^") {
		return "", fmt.Errorf("unsafe forced command path or ID")
	}
	k, _, e := publicKey(key)
	if e != nil {
		return "", e
	}
	return forcedLine(goos, exe, "dispatch rpc --node "+id, k, "hev-node-"+id), nil
}

// forcedLine builds a restricted authorized_keys line for a validated
// executable path, fixed arguments and public key.
func forcedLine(goos, exe, args, key, comment string) string {
	if goos == "windows" {
		exe = strings.ReplaceAll(exe, "\\", "/")
	}
	command := "\"" + exe + "\" " + args
	// authorized_keys escapes double quotes and backslashes inside command="".
	command = strings.ReplaceAll(strings.ReplaceAll(command, "\\", "\\\\"), "\"", "\\\"")
	return "restrict,command=\"" + command + "\" " + key + " " + comment
}
func RemoveLine(b []byte, line string) []byte {
	parts := strings.SplitAfter(string(b), "\n")
	out := ""
	for _, p := range parts {
		if strings.TrimSuffix(strings.TrimSuffix(p, "\n"), "\r") != line {
			out += p
		}
	}
	return []byte(out)
}
func (s Store) Accesses() ([]Access, error) {
	entries, e := os.ReadDir(s.Dir)
	if os.IsNotExist(e) {
		return []Access{}, nil
	}
	if e != nil {
		return nil, e
	}
	out := []Access{}
	for _, f := range entries {
		if strings.HasPrefix(f.Name(), "access-") && strings.HasSuffix(f.Name(), ".json") {
			var a Access
			if e = read(filepath.Join(s.Dir, f.Name()), &a); e != nil {
				return nil, e
			}
			var used time.Time
			if read(filepath.Join(s.Dir, "lastused-"+a.ID), &used) == nil {
				a.LastUsed = used
			}
			out = append(out, a)
		}
	}
	return out, nil
}
func (s Store) Accept(code, path, exe string, admin bool) (Access, error) {
	return s.AcceptWith(code, path, exe, admin, nil)
}

// AcceptWith grants the request with the listed capabilities.
func (s Store) AcceptWith(code, path, exe string, admin bool, allow []string) (Access, error) {
	var q Request
	var a Access
	allow, e := validCapabilities(allow)
	if e != nil {
		return a, e
	}
	if e := Decode(code, &q); e != nil {
		return a, e
	}
	if e := ValidateInvite(q.Invite, time.Now()); e != nil {
		return a, e
	}
	key, _, e := publicKey(q.Key)
	if e != nil {
		return a, e
	}
	unlock, e := s.lock()
	if e != nil {
		return a, e
	}
	defer unlock()
	var i Invite
	ip := filepath.Join(s.Dir, "invite-"+q.Invite.Token+".json")
	if e = read(ip, &i); e != nil {
		return a, fmt.Errorf("invitation missing or already consumed: %w", e)
	}
	expected := q.Invite
	expected.Expires = i.Expires
	if i != expected || !i.Expires.Equal(q.Invite.Expires) {
		return a, fmt.Errorf("invitation differs from host record")
	}
	return s.grant(i, key, path, exe, admin, allow, ip)
}

// grant installs key for invitation i with the forced command and records the
// access. The caller holds the lock; consume is removed before the key is
// written so a failure cannot replay the invitation.
func (s Store) grant(i Invite, key, path, exe string, admin bool, allow []string, consume string) (Access, error) {
	var a Access
	grants, e := s.Accesses()
	if e != nil {
		return a, e
	}
	for _, g := range grants {
		if g.Name == i.Name || g.Key == key {
			return a, fmt.Errorf("name or key already granted; remove first")
		}
	}
	line, e := KeyLine(runtime.GOOS, exe, i.Token, key)
	if e != nil {
		return a, e
	}
	a = Access{ID: i.Token, Name: i.Name, Key: key, Path: path, Line: line, Added: time.Now().UTC()}
	if len(allow) > 0 {
		a.Allow = allow
	}
	ap := filepath.Join(s.Dir, "access-"+a.ID+".json")
	_, e = appendLine(path, admin, line, func(sep string) error {
		// Consume before granting; failures cannot accidentally replay a
		// request. The record, with its separator, is durable before the key
		// line exists, so a crash cannot strand the line without it.
		if e := os.Remove(consume); e != nil {
			return e
		}
		a.SeparatorPrefix = sep
		return save(ap, a)
	})
	if e != nil {
		_ = os.Remove(ap)
		return a, e
	}
	return a, nil
}

// appendLine appends one line to an authorized_keys file after securing it.
// When the file did not end in a newline it inserts one, and the separator
// marker (a hash of the bytes before it) lets removeOwned drop it again.
// beforeWrite receives the marker so the caller can record it durably before
// the file changes. appendLine returns the marker too.
func appendLine(path string, admin bool, line string, beforeWrite func(sep string) error) (string, error) {
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		return "", e
	}
	b, e := os.ReadFile(path)
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return "", e
	}
	f, e := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
	if e != nil {
		return "", e
	}
	if e = f.Close(); e != nil {
		return "", e
	}
	if e = secure(path, admin); e != nil {
		return "", e
	}
	sep := ""
	if len(b) > 0 && b[len(b)-1] != '\n' {
		sep = fmt.Sprintf("%x", sha256.Sum256(b))
	}
	if e = beforeWrite(sep); e != nil {
		return "", e
	}
	payload := line + "\n"
	if sep != "" {
		payload = "\n" + payload
	}
	f, e = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if e != nil {
		return sep, e
	}
	_, e = f.WriteString(payload)
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e == nil {
		e = closeErr
	}
	return sep, e
}

// removeOwned drops exactly line, which hev added, from an authorized_keys
// file, replacing it atomically. The caller holds the lock.
//
// When hev first appended to a file that lacked a final newline it inserted
// one (sep). That newline can only go once no hev line follows it, which may
// be a different, later removal: invitations and grants overlap. A marker
// that cannot be applied yet moves to separators.json for its file, so the
// last owned line to go restores the original bytes exactly.
func (s Store) removeOwned(path, line, sep string) error {
	b, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	sp := filepath.Join(s.Dir, "separators.json")
	seps := map[string]string{}
	if e = read(sp, &seps); e != nil && !errors.Is(e, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", sp, e)
	}
	clean := RemoveLine(b, line)
	restored := false
	for _, h := range []string{sep, seps[path]} {
		if h != "" && len(clean) > 0 && clean[len(clean)-1] == '\n' && fmt.Sprintf("%x", sha256.Sum256(clean[:len(clean)-1])) == h {
			clean, restored = clean[:len(clean)-1], true
			break
		}
	}
	if e = atomicFile(path, strings.HasSuffix(path, "administrators_authorized_keys"), func(p string) error { return os.WriteFile(p, clean, 0600) }); e != nil {
		return e
	}
	want := seps[path]
	switch {
	case restored || !s.ownsLine(path, line):
		// Applied, or no hev line is left whose removal could apply it (the
		// file was edited by hand).
		want = ""
	case sep != "":
		want = sep
	}
	if want == seps[path] {
		return nil
	}
	if want == "" {
		delete(seps, path)
	} else {
		seps[path] = want
	}
	if len(seps) == 0 {
		if e = os.Remove(sp); errors.Is(e, os.ErrNotExist) {
			return nil
		}
		return e
	}
	return save(sp, seps)
}

// ownsLine reports whether a grant or the enrollment key other than except
// still has a line in path. It errs towards true, which keeps a marker.
func (s Store) ownsLine(path, except string) bool {
	grants, e := s.Accesses()
	if e != nil {
		return true
	}
	for _, a := range grants {
		if a.Path == path && a.Line != except {
			return true
		}
	}
	var rec enrollRecord
	if e = read(filepath.Join(s.Dir, "enroll.json"), &rec); e != nil {
		return !errors.Is(e, os.ErrNotExist)
	}
	return rec.Path == path && rec.Line != except
}
func (s Store) Authenticate(id, original string) (string, error) {
	a, e := s.Grant(id, original)
	return a.Name, e
}

// Grant authenticates like Authenticate and returns the whole access record,
// read fresh on every RPC so capability changes apply to the next call.
func (s Store) Grant(id, original string) (Access, error) {
	if !ValidName(id) || original != "hev dispatch rpc" {
		return Access{}, fmt.Errorf("dispatch RPC only")
	}
	var a Access
	if e := read(filepath.Join(s.Dir, "access-"+id+".json"), &a); e != nil || a.ID != id || a.Name == "" {
		return Access{}, fmt.Errorf("access revoked or unknown")
	}
	// Advisory usage is separate from authorization; contention or interruption
	// must never corrupt a grant or deny an otherwise authorized RPC.
	_ = save(filepath.Join(s.Dir, "lastused-"+id), time.Now().UTC())
	return a, nil
}

// SetAllow adds or removes one capability on an existing grant without
// touching its key. The record is replaced atomically so a concurrent RPC
// reads either the old or the new grant.
func (s Store) SetAllow(name, capability string, on bool) (Access, error) {
	if _, e := validCapabilities([]string{capability}); e != nil {
		return Access{}, e
	}
	unlock, e := s.lock()
	if e != nil {
		return Access{}, e
	}
	defer unlock()
	grants, e := s.Accesses()
	if e != nil {
		return Access{}, e
	}
	for _, a := range grants {
		if a.Name != name {
			continue
		}
		allow := slices.DeleteFunc(slices.Clone(a.Allow), func(c string) bool { return c == capability })
		if on {
			allow = append(allow, capability)
		}
		if a.Allow, e = validCapabilities(allow); e != nil {
			return a, e
		}
		if len(a.Allow) == 0 {
			a.Allow = nil
		}
		record := a
		record.LastUsed = time.Time{}
		if e = save(filepath.Join(s.Dir, "access-"+a.ID+".json"), record); e != nil {
			return a, e
		}
		return a, nil
	}
	return Access{}, fmt.Errorf("unknown teammate %s", name)
}
func (s Store) Remove(name string) error {
	unlock, e := s.lock()
	if e != nil {
		return e
	}
	defer unlock()
	invited, e := s.removeInvitations(name)
	if e != nil {
		return e
	}
	grants, e := s.Accesses()
	if e != nil {
		return e
	}
	for _, a := range grants {
		if a.Name != name {
			continue
		}
		if e = os.Remove(filepath.Join(s.Dir, "access-"+a.ID+".json")); e != nil {
			return e
		}
		_ = os.Remove(filepath.Join(s.Dir, "lastused-"+a.ID))
		return s.removeOwned(a.Path, a.Line, a.SeparatorPrefix)
	}
	if invited {
		return nil
	}
	return fmt.Errorf("unknown teammate %s", name)
}

// atomicFile prepares, secures and fsyncs a sibling before replacing the
// destination, then syncs the directory so the replacement is durable.
func atomicFile(path string, admin bool, write func(string) error) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".hev-keys-*")
	if e != nil {
		return e
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if e = f.Close(); e != nil {
		return e
	}
	if e = write(tmp); e != nil {
		return e
	}
	if e = secure(tmp, admin); e != nil {
		return e
	}
	if e = syncPath(tmp); e != nil {
		return e
	}
	if e = platformops.Rename(tmp, path); e != nil {
		return e
	}
	return syncDir(filepath.Dir(path))
}

func syncPath(p string) error {
	f, e := os.OpenFile(p, os.O_RDWR, 0)
	if e != nil {
		return e
	}
	e = f.Sync()
	if closeErr := f.Close(); e == nil {
		e = closeErr
	}
	return e
}

func syncDir(dir string) error {
	d, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer d.Close()
	return platformops.SyncDir(d)
}

// hevdTokenPrefix marks a grant's hevd credential (see MintHEVD).
const hevdTokenPrefix = "hevg_"

// A grant's hevd credential is its second key, not a capability: hevd
// dispatch requests that present the token whose SHA-256 the grant records
// act with exactly the identity and capabilities its SSH key has. The token
// is never stored; revoking the grant revokes both.
func hevdTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ValidHEVDToken reports whether token has the shape MintHEVD makes.
func ValidHEVDToken(token string) bool {
	rest, ok := strings.CutPrefix(token, hevdTokenPrefix)
	if !ok || len(rest) != 43 {
		return false
	}
	_, e := base64.RawURLEncoding.DecodeString(rest)
	return e == nil
}

// MintHEVD issues a new hevd credential for the grant named name, replacing
// any earlier one, and returns the token once. Only its hash is kept.
func (s Store) MintHEVD(name string) (string, Access, error) {
	unlock, e := s.lock()
	if e != nil {
		return "", Access{}, e
	}
	defer unlock()
	grants, e := s.Accesses()
	if e != nil {
		return "", Access{}, e
	}
	for _, a := range grants {
		if a.Name != name {
			continue
		}
		b := make([]byte, 32)
		if _, e = rand.Read(b); e != nil {
			return "", a, e
		}
		token := hevdTokenPrefix + base64.RawURLEncoding.EncodeToString(b)
		a.HEVDTokenSHA256 = hevdTokenHash(token)
		record := a
		record.LastUsed = time.Time{}
		if e = save(filepath.Join(s.Dir, "access-"+a.ID+".json"), record); e != nil {
			return "", a, e
		}
		return token, a, nil
	}
	return "", Access{}, fmt.Errorf("unknown teammate %s", name)
}

// GrantHEVD authenticates a hevd credential and returns its grant. It reads
// the same host-owned records as Grant, so `hev nodes revoke` ends both.
func (s Store) GrantHEVD(token string) (Access, error) {
	if !ValidHEVDToken(token) {
		return Access{}, fmt.Errorf("access revoked or unknown")
	}
	want := hevdTokenHash(token)
	grants, e := s.Accesses()
	if e != nil {
		return Access{}, fmt.Errorf("access revoked or unknown")
	}
	for _, a := range grants {
		if a.HEVDTokenSHA256 != "" && subtle.ConstantTimeCompare([]byte(a.HEVDTokenSHA256), []byte(want)) == 1 && ValidName(a.ID) && a.Name != "" {
			return a, nil
		}
	}
	return Access{}, fmt.Errorf("access revoked or unknown")
}
