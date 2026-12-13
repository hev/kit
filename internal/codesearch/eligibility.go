package codesearch

import (
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/hev/kit/internal/redact"
)

// Fingerprints never leave this predicate. Any detected secret excludes the
// entire original file so that hashes always describe the exact source bytes.
var scrubber = sync.OnceValues(func() (*redact.Scrubber, error) {
	return redact.New(make([]byte, 32))
})

// Match the gateway's case-insensitive exclusions before sending bytes.
// Kit's general scrubber has different boundaries and deliberately preserves
// well-formed vault references. Keep this stricter policy local to code search.
const whitespace = `[\s\v\x85\p{Z}]`

var credential = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`op://`, `ops_[a-z0-9_+/-]{16,}`,
	`(?:whsec_|tpuf_|hk_|sk-)[a-z0-9_-]{16,}`, `(?:hev|hvl)_[a-z0-9]{24,}`,
	`eyj[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+`,
	`-----BEGIN [^\n]*(?:PRIVATE KEY|CERTIFICATE)`,
	`[a-z][a-z0-9+.-]*://[^\s/@]+:[^\s/@]+@`,
	`gh[pousr]_`, `github_pat_`, `AKIA`, `sk-proj-`, `xox[a-z]-`,
	`bearer` + whitespace + `+\S+`,
	`(?:password|passwd|secret|token|authorization|api[_-]?key)["']?` + whitespace + `*[:=]` + whitespace + `*["']?[a-z0-9_+./=-]{8,}`,
}, "|"))

var shaPattern = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)

func objectID(id string) bool { return shaPattern.MatchString(id) }

func sensitive(text string) bool {
	if credential.MatchString(text) {
		return true
	}
	scrub, err := scrubber()
	if err != nil {
		return true
	}
	_, found := scrub.Text(text)
	return len(found) != 0
}

func safePath(p string) bool {
	if len(p) > 1024 || p == "." || !fs.ValidPath(p) || strings.ContainsAny(p, ":\\") ||
		strings.IndexFunc(p, unicode.IsControl) >= 0 || !filepath.IsLocal(filepath.FromSlash(p)) {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(p), "/") {
		switch part {
		case ".git", ".ssh", ".aws", ".netrc", ".npmrc", "id_rsa", "id_ed25519", "node_modules", "vendor", "target":
			return false
		}
		if strings.HasPrefix(part, ".env") || strings.Contains(part, "secret") ||
			strings.Contains(part, "credential") || strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".key") {
			return false
		}
	}
	return !sensitive(p)
}

func validBranch(name string) bool {
	if name == "" || name == "HEAD" || len(name) > 256 || !utf8.ValidString(name) || strings.HasPrefix(name, "-") ||
		strings.ContainsAny(name, " ~^:?*[\\") || strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.HasSuffix(name, ".") || strings.IndexFunc(name, unicode.IsControl) >= 0 || sensitive(name) {
		return false
	}
	for _, p := range strings.Split(name, "/") {
		if p == "" || strings.HasPrefix(p, ".") || strings.HasSuffix(p, ".lock") {
			return false
		}
	}
	return true
}
