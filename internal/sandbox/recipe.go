// Package sandbox owns credential-free Firecracker images and disposable workers.
package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

type Recipe struct {
	Size        string `toml:"size" json:"size"`
	WarmCmd     string `toml:"warm_cmd" json:"-"`
	IdleTimeout string `toml:"idle_timeout" json:"-"`
	Network     string `toml:"network" json:"network"`
}

func Defaults() Recipe { return Recipe{Size: "standard", IdleTimeout: "5m", Network: "egress"} }
func Parse(data []byte) (Recipe, error) {
	r := Defaults()
	md, err := toml.Decode(string(data), &r)
	if err != nil {
		return r, errors.New("sandbox recipe: invalid TOML")
	}
	if len(md.Undecoded()) > 0 {
		return r, errors.New("sandbox recipe: unknown field")
	}
	return r, r.Validate()
}
func LoadRecipe(dir string) (Recipe, error) {
	b, e := os.ReadFile(filepath.Join(dir, ".hev", "sandbox.toml"))
	if os.IsNotExist(e) {
		return Defaults(), nil
	}
	if e != nil {
		return Recipe{}, errors.New("sandbox recipe: cannot read")
	}
	return Parse(b)
}
func (r Recipe) Validate() error {
	if r.Size != "small" && r.Size != "standard" && r.Size != "large" {
		return errors.New("sandbox recipe: size must be small, standard or large")
	}
	d, e := time.ParseDuration(r.IdleTimeout)
	if e != nil || d <= 0 || d > 30*time.Minute {
		return errors.New("sandbox recipe: idle_timeout must be positive and at most 30m")
	}
	if r.Network != "egress" && r.Network != "none" {
		return errors.New("sandbox recipe: network must be egress or none")
	}
	if len(r.WarmCmd) > 4096 {
		return errors.New("sandbox recipe: warm_cmd exceeds limit")
	}
	return nil
}
func (r Recipe) Timeout() time.Duration { d, _ := time.ParseDuration(r.IdleTimeout); return d }
func (r Recipe) Resources() (int, int) {
	switch r.Size {
	case "small":
		return 2, 2048
	case "large":
		return 8, 16384
	default:
		return 4, 4096
	}
}

var component = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)

func Component(s string) error {
	if !component.MatchString(s) || s == "." || s == ".." || Redact(s) != s {
		return errors.New("sandbox: invalid name (use a bounded path-free identifier)")
	}
	return nil
}
func RepoKey(repo string) (string, error) {
	// Preserve the owner/repository distinction without ambiguous owner-repo pairs.
	parts := regexp.MustCompile(`/`).Split(repo, -1)
	if len(parts) != 2 {
		return "", errors.New("sandbox: repo must be owner/repo")
	}
	for _, p := range parts {
		if e := Component(p); e != nil {
			return "", e
		}
	}
	key := strings.ReplaceAll(parts[0], "-", "--") + "-" + strings.ReplaceAll(parts[1], "-", "--")
	if len(key) > 240 {
		sum := sha256.Sum256([]byte(repo))
		key = parts[0][:min(20, len(parts[0]))] + "-" + parts[1][:min(20, len(parts[1]))] + "-" + hex.EncodeToString(sum[:])
	}
	return key, nil
}

func mRecipe(m Manifest) Recipe { r := Defaults(); r.Size = m.Size; return r }
