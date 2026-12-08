package hevdnet

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/platformops"
)

// HostsDir holds one TOML file per endpoint written by `hev peers hosts set`,
// beside the config file. Each file is an Endpoint (url, token, grant). A
// host named both here and in [peers.hosts] is an error, never a choice.
func HostsDir(configPath string) string {
	if configPath == "" {
		configPath = ConfigPath()
	}
	return filepath.Join(filepath.Dir(configPath), "peers-hosts")
}

// MinTokenLen matches the listener's own minimum.
const MinTokenLen = 32

var hostName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,127}$`)

// ValidHostName reports whether name can key an endpoint and name its file.
func ValidHostName(name string) bool {
	return hostName.MatchString(name) && !strings.Contains(name, "..")
}

// Validate checks an endpoint without quoting its token.
func (ep Endpoint) Validate() error {
	u, err := url.Parse(ep.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid hevd endpoint url")
	}
	if len(ep.Token) < MinTokenLen || strings.ContainsAny(ep.Token, " \t\r\n") {
		return errors.New("invalid hevd endpoint token")
	}
	if ep.Grant != "" && !ValidGrantToken(ep.Grant) {
		return errors.New("invalid hevd grant credential")
	}
	if ep.Transport != "" && ep.Transport != "hevd" && ep.Transport != "ssh" {
		return errors.New("invalid peers transport")
	}
	if ep.Owner != "" && !ValidOwnerToken(ep.Owner) {
		return errors.New("invalid hevd owner key")
	}
	return nil
}

// ValidGrantToken matches nodes.ValidHEVDToken's shape (kept here so the
// client package does not import nodes).
func ValidGrantToken(s string) bool {
	rest, ok := strings.CutPrefix(s, "hevg_")
	return ok && len(rest) == 43 && strings.Trim(rest, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") == ""
}

func mergeHostFiles(configPath string, cfg *NetworkConfig) error {
	dir := HostsDir(configPath)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return errors.New("invalid peers configuration: hosts directory unreadable")
	}
	for _, f := range entries {
		name, ok := strings.CutSuffix(f.Name(), ".toml")
		if !ok || f.IsDir() {
			continue
		}
		if !ValidHostName(name) {
			return fmt.Errorf("invalid peers configuration: bad host file name %q", name)
		}
		p := filepath.Join(dir, f.Name())
		if err := privateFile(p); err != nil {
			return fmt.Errorf("invalid peers configuration: %s: %w", name, err)
		}
		var ep Endpoint
		md, err := toml.DecodeFile(p, &ep)
		if err != nil {
			return fmt.Errorf("invalid peers configuration: %s is unreadable", name)
		}
		if len(md.Undecoded()) > 0 {
			return fmt.Errorf("invalid peers configuration: %s has unknown keys", name)
		}
		if _, dup := cfg.Hosts[name]; dup {
			return fmt.Errorf("invalid peers configuration: %s is in both [peers.hosts] and %s", name, dir)
		}
		if cfg.Hosts == nil {
			cfg.Hosts = map[string]Endpoint{}
		}
		cfg.Hosts[name] = ep
	}
	return nil
}

// privateFile refuses a token file other users could read (Unix).
func privateFile(p string) error {
	st, err := os.Lstat(p)
	if err != nil {
		return errors.New("unreadable")
	}
	if !st.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
		return errors.New("readable by other users; chmod 600")
	}
	return nil
}

// HostInfo is an endpoint without its secrets, for listing.
type HostInfo struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Source string `json:"source"`
	Grant  bool   `json:"grant"`
	Owner  bool   `json:"owner"`
	Error  string `json:"error,omitempty"`
}

// ListHosts describes every endpoint without tokens.
func ListHosts(configPath string) ([]HostInfo, error) {
	if configPath == "" {
		configPath = ConfigPath()
	}
	var inline struct {
		Peers NetworkConfig `toml:"peers"`
	}
	if _, err := toml.DecodeFile(configPath, &inline); err != nil && !os.IsNotExist(err) {
		return nil, errors.New("invalid peers configuration")
	}
	cfg, err := LoadNetworkConfig(configPath)
	if err != nil {
		return nil, err
	}
	out := []HostInfo{}
	for name, ep := range cfg.Hosts {
		h := HostInfo{Name: name, URL: ep.URL, Source: "file", Grant: ep.Grant != "", Owner: ep.Owner != ""}
		if _, ok := inline.Peers.Hosts[name]; ok {
			h.Source = "config"
		}
		if err := ep.Validate(); err != nil {
			h.Error = err.Error()
			if _, uerr := url.Parse(ep.URL); uerr != nil {
				h.URL = ""
			}
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// SetHost writes or updates the endpoint file for name. Empty fields of ep
// keep their current value, so the token, grant and owner key can be set
// separately.
func SetHost(configPath, name string, ep Endpoint) (Endpoint, error) {
	return UpdateHost(configPath, name, ep, false)
}

// UpdateHost is SetHost that can also drop the owner key (clearOwner), so
// owner-authority operations to name go back to SSH.
func UpdateHost(configPath, name string, ep Endpoint, clearOwner bool) (Endpoint, error) {
	if !ValidHostName(name) {
		return Endpoint{}, fmt.Errorf("invalid host name %q", name)
	}
	if configPath == "" {
		configPath = ConfigPath()
	}
	var inline struct {
		Peers NetworkConfig `toml:"peers"`
	}
	if _, err := toml.DecodeFile(configPath, &inline); err != nil && !os.IsNotExist(err) {
		return Endpoint{}, errors.New("invalid peers configuration")
	}
	if _, ok := inline.Peers.Hosts[name]; ok {
		return Endpoint{}, fmt.Errorf("%s is configured inline in [peers.hosts.%s]; edit or remove it there first", name, name)
	}
	dir := HostsDir(configPath)
	p := filepath.Join(dir, name+".toml")
	var cur Endpoint
	if _, err := os.Stat(p); err == nil {
		if err := privateFile(p); err != nil {
			return Endpoint{}, fmt.Errorf("%s: %w", name, err)
		}
		if _, err := toml.DecodeFile(p, &cur); err != nil {
			return Endpoint{}, fmt.Errorf("%s endpoint file is unreadable", name)
		}
	}
	if ep.URL != "" {
		cur.URL = ep.URL
	}
	if ep.Token != "" {
		cur.Token = ep.Token
	}
	if ep.Grant != "" {
		cur.Grant = ep.Grant
	}
	if ep.Transport != "" {
		cur.Transport = ep.Transport
	}
	if ep.Owner != "" {
		cur.Owner = ep.Owner
	}
	if clearOwner {
		if ep.Owner != "" {
			return Endpoint{}, errors.New("cannot both set and clear the owner key")
		}
		cur.Owner = ""
	}
	if err := cur.Validate(); err != nil {
		return Endpoint{}, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Endpoint{}, errors.New("cannot create peers hosts directory")
	}
	var b strings.Builder
	if err := toml.NewEncoder(&b).Encode(cur); err != nil {
		return Endpoint{}, err
	}
	if err := platformops.WriteFileAtomic(p, []byte(b.String()), 0o600); err != nil {
		return Endpoint{}, errors.New("cannot write endpoint file")
	}
	return cur, nil
}

// RemoveHost deletes the endpoint file for name.
func RemoveHost(configPath, name string) error {
	if !ValidHostName(name) {
		return fmt.Errorf("invalid host name %q", name)
	}
	err := os.Remove(filepath.Join(HostsDir(configPath), name+".toml"))
	if os.IsNotExist(err) {
		return fmt.Errorf("no endpoint file for %s", name)
	}
	return err
}

// Idempotency keys: "ik_" and 32 lowercase hex digits from crypto/rand.
var idemKey = regexp.MustCompile(`^ik_[0-9a-f]{32}$`)

// NewIdempotencyKey makes a fresh key for one mutation.
func NewIdempotencyKey() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "ik_" + hex.EncodeToString(b)
}

// ValidIdempotencyKey reports whether k has NewIdempotencyKey's shape.
func ValidIdempotencyKey(k string) bool { return idemKey.MatchString(k) }
