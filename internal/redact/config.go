package redact

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/platformops"
)

var publicToken = regexp.MustCompile(`v4\.public\.[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)?`)

// PublicTokens removes license tokens from diagnostics and derived metadata.
func PublicTokens(value string) string {
	return publicToken.ReplaceAllString(value, "[REDACTED]")
}

// Slack credential shapes: an Authorization header and every Slack token
// form (xoxb-, xoxp-, xoxe-, xoxe.xoxp-, ...).
var (
	bearerHeader = regexp.MustCompile(`(?i)(authorization:\s*)?bearer\s+\S+`)
	slackToken   = regexp.MustCompile(`xox[a-z.-]+-[A-Za-z0-9._-]+`)
)

// SlackCredentials removes Bearer headers and Slack tokens from text a
// server sent back. Run it before truncating, so no token prefix survives.
func SlackCredentials(value string) string {
	value = bearerHeader.ReplaceAllString(value, "[redacted]")
	return slackToken.ReplaceAllString(value, "[redacted]")
}

// ConfigSecret masks a configured credential, including malformed values.
func ConfigSecret(value string) string {
	if value == "" {
		return ""
	}
	return "[REDACTED]"
}

// ConfigPath follows the same HEV_CONFIG override as the daemon.
func ConfigPath() (string, error) {
	if p := os.Getenv("HEV_CONFIG"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".hev", "config.toml"), nil
}

// Load reads capture.redact (default true) and securely persists a random
// capture.redact_salt. A nil scrubber means explicit opt-out. Callers must stop
// ingestion on errors, never silently fall back to raw text.
func Load() (*Scrubber, error) {
	path, err := ConfigPath()
	if err != nil {
		return nil, err
	}
	return LoadFile(path)
}

// LoadFile is also used by archive migration to share the ingestion identity.
func LoadFile(path string) (*Scrubber, error) {
	if err := platformops.RequireTraceWrites(); err != nil {
		return nil, err
	}
	if err := platformops.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	// Lock first creation across CLI and daemon processes, not merely goroutines.
	release, err := platformops.LockPath(path+".redact.lock", false)
	if err != nil {
		return nil, fmt.Errorf("redaction config lock: %w", err)
	}
	defer release()
	info, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("redaction config must be a regular file")
	}
	if runtime.GOOS == "windows" && err == nil {
		if err := platformops.SecureFile(path); err != nil {
			return nil, err
		}
	}
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var cfg struct {
		Capture struct {
			Redact *bool  `toml:"redact"`
			Salt   string `toml:"redact_salt"`
		} `toml:"capture"`
	}
	if _, err = toml.Decode(string(b), &cfg); err != nil {
		return nil, fmt.Errorf("invalid TOML in redaction config")
	}
	if cfg.Capture.Redact != nil && !*cfg.Capture.Redact {
		return nil, nil
	}
	if cfg.Capture.Salt != "" {
		salt, err := hex.DecodeString(cfg.Capture.Salt)
		if err != nil || len(salt) != 32 {
			return nil, fmt.Errorf("capture.redact_salt must be 32 bytes encoded as hex")
		}
		if err = platformops.SecureFile(path); err != nil {
			return nil, err
		}
		return New(salt)
	}
	// An explicitly empty field is an invalid identity, not permission to rotate.
	var generic map[string]any
	if _, err = toml.Decode(string(b), &generic); err != nil {
		return nil, err
	}
	if capture, ok := generic["capture"].(map[string]any); ok {
		if _, ok := capture["redact_salt"]; ok {
			return nil, fmt.Errorf("capture.redact_salt is empty")
		}
	}
	salt := make([]byte, 32)
	if _, err = rand.Read(salt); err != nil {
		return nil, err
	}
	line := "redact_salt = \"" + hex.EncodeToString(salt) + "\"\n"
	text := string(b)
	// Insert at the beginning of the capture table, preserving all existing
	// comments, unknown settings and credentials exactly as the operator wrote them.
	header := regexp.MustCompile(`(?m)^\s*\[capture\][ \t]*(?:#[^\n]*)?\r?$`).FindStringIndex(text)
	if header == nil {
		if capture, ok := generic["capture"].(map[string]any); ok {
			capture["redact_salt"] = hex.EncodeToString(salt)
			var buf bytes.Buffer
			if err := toml.NewEncoder(&buf).Encode(generic); err != nil {
				return nil, err
			}
			text = buf.String()
		} else {
			text += "\n[capture]\n" + line
		}
	} else {
		pos := header[1]
		text = text[:pos] + "\n" + line + text[pos:]
	}
	// Validate before replacing: unusual TOML table syntax must fail closed.
	if _, err = toml.Decode(text, &cfg); err != nil {
		return nil, err
	}
	tmp, err := platformops.CreateTemp(filepath.Dir(path), ".redact-config-*")
	if err != nil {
		return nil, err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.WriteString(text); err != nil {
		tmp.Close()
		return nil, err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return nil, err
	}
	if err = tmp.Close(); err != nil {
		return nil, err
	}
	if err = platformops.Rename(name, path); err != nil {
		return nil, err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if err = platformops.SyncDir(dir); err != nil {
		return nil, err
	}
	return New(salt)
}

// LockArchive serializes current-version archive writers with upgrade cleanup.
// Older daemons must be stopped before upgrading; they do not honor this lock.
func LockArchive() (func(), error) {
	return LockArchiveScope("")
}

// LockArchiveScope serializes writers and migration for one destination.
func LockArchiveScope(scope string) (func(), error) {
	if err := platformops.RequireTraceWrites(); err != nil {
		return nil, err
	}
	config, err := ConfigPath()
	if err != nil {
		return nil, err
	}
	if err = platformops.MkdirAll(filepath.Dir(config), 0700); err != nil {
		return nil, err
	}
	name := config + ".archive.lock"
	if scope != "" {
		name += "." + scope
	}
	return platformops.LockPath(name, false)
}
