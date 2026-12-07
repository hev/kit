// Package cluster provides opt-in encrypted membership and bounded usage facts.
package cluster

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/hostlabel"
	"github.com/hev/kit/internal/workspace"
)

type Config struct {
	Bind          string   `toml:"bind"`
	Advertise     string   `toml:"advertise"`
	Seeds         []string `toml:"seeds"`
	KeyRef        string   `toml:"key_ref"`
	KeyOpRef      string   `toml:"key_op_ref,omitempty"`
	Name          string   `toml:"name"`
	Network       string   `toml:"network,omitempty"`
	Workspace     string   `toml:"-"`
	AllowWildcard bool     `toml:"allow_wildcard"`
}

func (c *Config) normalize() {
	if c == nil {
		return
	}
	if strings.TrimSpace(c.KeyRef) == "" && strings.TrimSpace(c.KeyOpRef) != "" {
		c.KeyRef = strings.TrimSpace(c.KeyOpRef)
	}
}

func LoadConfig(path string) (*Config, error) {
	return LoadConfigForHost(path, "")
}

func LoadConfigForHost(path, host string) (*Config, error) {
	if path == "" {
		path = os.Getenv("HEV_CONFIG")
	}
	if path == "" {
		h, _ := os.UserHomeDir()
		path = filepath.Join(h, ".hev", "config.toml")
	}
	var file struct {
		Cluster    *Config        `toml:"cluster"`
		Workspaces map[string]any `toml:"workspaces"`
	}
	_, err := toml.DecodeFile(path, &file)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		var p toml.ParseError
		if errors.As(err, &p) {
			return nil, fmt.Errorf("invalid cluster configuration at line %d", p.Position.Line)
		}
		var line int
		if n, _ := fmt.Sscanf(err.Error(), "toml: line %d", &line); n == 1 {
			return nil, fmt.Errorf("invalid cluster configuration at line %d", line)
		}
		return nil, errors.New("invalid cluster configuration")
	}
	file.Cluster.normalize()
	if len(file.Workspaces) > 0 {
		wsCfg, err := workspace.Read(path)
		if err != nil {
			return nil, err
		}
		self := host
		if self == "" && file.Cluster != nil && file.Cluster.Name != "" {
			self = file.Cluster.Name
		}
		if self == "" {
			self = hostlabel.Self(os.Hostname)
		}
		names := make([]string, 0, len(wsCfg.Workspaces))
		for name := range wsCfg.Workspaces {
			names = append(names, name)
		}
		sort.Strings(names)
		var matched []string
		for _, name := range names {
			w := wsCfg.Workspaces[name]
			if !w.Archived && w.Cluster.Configured() && wsCfg.AllowsHost(wsCfg.Selection(name, ""), self) {
				matched = append(matched, name)
			}
		}
		if len(matched) > 1 {
			return nil, errors.New("ambiguous workspace cluster configuration for this host")
		}
		if len(matched) == 1 {
			wsName := matched[0]
			wc := wsCfg.Workspaces[wsName].Cluster
			resolved := &Config{
				Bind:          wc.Bind,
				Advertise:     wc.Advertise,
				Seeds:         slices.Clone(wc.Seeds),
				KeyRef:        wc.EffectiveKeyRef(),
				Name:          wc.Name,
				Network:       wc.Network,
				Workspace:     wsName,
				AllowWildcard: wc.AllowWildcard,
			}
			// Inherit only host-local listener settings when bind is placed under
			// [cluster]; never inherit seeds or encryption keys across workspaces.
			if resolved.Bind == "" && file.Cluster != nil && file.Cluster.Bind != "" {
				resolved.Bind = file.Cluster.Bind
				if resolved.Advertise == "" {
					resolved.Advertise = file.Cluster.Advertise
				}
				if resolved.Name == "" {
					resolved.Name = file.Cluster.Name
				}
				if !resolved.AllowWildcard {
					resolved.AllowWildcard = file.Cluster.AllowWildcard
				}
			}
			if err := resolved.Validate(); err != nil {
				return nil, err
			}
			return resolved, nil
		}
	}
	if file.Cluster != nil {
		if err = file.Cluster.Validate(); err != nil {
			return nil, err
		}
	}
	return file.Cluster, nil
}
func address(s string, wildcard bool) (string, int, error) {
	h, p, e := net.SplitHostPort(s)
	ip := net.ParseIP(h)
	n, ne := strconv.Atoi(p)
	if e != nil || ne != nil || ip == nil || n < 0 || n > 65535 || (!wildcard && ip.IsUnspecified()) {
		return "", 0, errors.New("cluster requires an explicit IP:port; wildcard requires allow_wildcard")
	}
	return h, n, nil
}
func (c Config) Validate() error {
	if _, _, e := address(c.Bind, c.AllowWildcard); e != nil {
		return e
	}
	if c.Advertise != "" {
		if _, p, e := address(c.Advertise, false); e != nil || p == 0 {
			return errors.New("invalid cluster advertise address")
		}
	}
	if len(c.Seeds) > 64 {
		return errors.New("too many cluster seeds")
	}
	for _, s := range c.Seeds {
		if _, p, e := address(s, false); e != nil || p == 0 {
			return errors.New("invalid cluster seed address")
		}
	}
	if c.KeyRef != "" && c.KeyOpRef != "" && strings.TrimSpace(c.KeyRef) != strings.TrimSpace(c.KeyOpRef) {
		return errors.New("conflicting cluster key references")
	}
	if strings.TrimSpace(c.KeyRef) == "" && strings.TrimSpace(c.KeyOpRef) == "" {
		return errors.New("cluster key_ref is required")
	}
	if c.Name != "" && !identifier(c.Name) {
		return errors.New("invalid cluster name (maximum 64 bytes)")
	}
	if c.Network != "" && !networkName(c.Network) {
		return errors.New("invalid cluster network")
	}
	return nil
}
func networkName(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r > '~' {
			return false
		}
	}
	return true
}
func identifier(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}
