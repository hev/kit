package dispatch

import (
	"fmt"
	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/harness"
	"github.com/hev/kit/internal/hevpaths"
	"github.com/hev/kit/internal/trace"
	"github.com/hev/kit/internal/workspace"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type Host struct {
	NoticeMember   string   `toml:"notice_member"`
	NoticeHost     string   `toml:"notice_host"`
	Driver         string   `toml:"driver"`
	Mode           string   `toml:"mode"`
	Workspace      string   `toml:"workspace"`
	HarnessWrapper []string `toml:"harness_wrapper"`
	ConfigPath     string   `toml:"config_path"`
	Env            []string `toml:"env"`
	SSH            string   `toml:"ssh"`
	Cap            int      `toml:"cap"`
	Local          bool     `toml:"local"`
	OS             string   `toml:"os"`
	PathPrefix     []string `toml:"path_prefix"`
	Namespace      string   `toml:"namespace"`
	// Transport is "" (hevd where served, else SSH), "hevd" or "ssh" (the
	// explicit legacy path). See transport.go.
	Transport string `toml:"transport"`
	// Endpoint names the [peers.hosts] entry for this host when it differs
	// from the SSH alias (for example ssh = "user@10.0.0.5").
	Endpoint string `toml:"endpoint"`
}
type ValidationConfig struct {
	AllowSameHost bool   `toml:"allow_same_host"`
	Host          string `toml:"host"`
	Harness       string `toml:"harness"`
	Model         string `toml:"model"`
	Effort        string `toml:"effort"`
}

// FollowConfig holds follow-through orchestrator round defaults.
type FollowConfig struct {
	Fallbacks FallbackChain `toml:"fallbacks"`
	Harness   string        `toml:"harness"`
	Model     string        `toml:"model"`
}

// FollowDefaults merges [orchestrate.follow] over the legacy [expedite] table.
func (c Config) FollowDefaults() FollowConfig {
	f := c.Orchestrate.Follow
	if f.Harness == "" {
		f.Harness = c.LegacyExpedite.Harness
	}
	if f.Model == "" {
		f.Model = c.LegacyExpedite.Model
	}
	return f
}

type OrchestrationConfig struct {
	Follow    FollowConfig  `toml:"follow"`
	Fallbacks FallbackChain `toml:"fallbacks"`
}

func (c Config) OrchestratorFallbacks() FallbackChain {
	if c.Orchestrate.Fallbacks != nil {
		return c.Orchestrate.Fallbacks
	}
	return c.Fallbacks
}

// RecoveryConfig bounds automatic host-local recovery ([recovery]).
type RecoveryConfig struct {
	Enabled     *bool  `toml:"enabled"`
	MaxAttempts *int   `toml:"max_attempts"`
	Backoff     string `toml:"backoff"`
	MaxBackoff  string `toml:"max_backoff"`
}

const (
	defaultRecoveryMaxAttempts = 3
	defaultRecoveryBackoff     = 30 * time.Second
	defaultRecoveryMaxBackoff  = 10 * time.Minute
)

func (r RecoveryConfig) EnabledOrDefault() bool {
	return r.Enabled == nil || *r.Enabled
}

func (r RecoveryConfig) MaxAttemptsOrDefault() int {
	if r.MaxAttempts == nil {
		return defaultRecoveryMaxAttempts
	}
	return *r.MaxAttempts
}

func (r RecoveryConfig) BackoffOrDefault() time.Duration {
	if strings.TrimSpace(r.Backoff) == "" {
		return defaultRecoveryBackoff
	}
	d, err := time.ParseDuration(r.Backoff)
	if err != nil || d <= 0 {
		return defaultRecoveryBackoff
	}
	return d
}

func (r RecoveryConfig) MaxBackoffOrDefault() time.Duration {
	base := r.BackoffOrDefault()
	if strings.TrimSpace(r.MaxBackoff) == "" {
		if base > defaultRecoveryMaxBackoff {
			return base
		}
		return defaultRecoveryMaxBackoff
	}
	d, err := time.ParseDuration(r.MaxBackoff)
	if err != nil || d <= 0 {
		return defaultRecoveryMaxBackoff
	}
	return d
}

func (r RecoveryConfig) validate() error {
	if r.MaxAttempts != nil && *r.MaxAttempts < 0 {
		return fmt.Errorf("recovery.max_attempts must be at least 0")
	}
	var base time.Duration
	if strings.TrimSpace(r.Backoff) != "" {
		d, err := time.ParseDuration(r.Backoff)
		if err != nil || d <= 0 {
			return fmt.Errorf("recovery.backoff must be a positive duration")
		}
		base = d
	}
	if strings.TrimSpace(r.MaxBackoff) != "" {
		d, err := time.ParseDuration(r.MaxBackoff)
		if err != nil || d <= 0 {
			return fmt.Errorf("recovery.max_backoff must be a positive duration")
		}
		if base == 0 {
			base = defaultRecoveryBackoff
		}
		if d < base {
			return fmt.Errorf("recovery.max_backoff must be at least recovery.backoff")
		}
	}
	return nil
}

type Config struct {
	SelectedWorkspace workspace.Selection `toml:"-"`
	Fallbacks         FallbackChain       `toml:"fallbacks"`
	Cap               int                 `toml:"cap"`
	// Classes caps concurrent runs per order class on this target.
	Classes    map[string]int   `toml:"classes"`
	Admission  Admission        `toml:"admission"`
	Recovery   RecoveryConfig   `toml:"recovery"`
	Validation ValidationConfig `toml:"validation"`
	// Orchestrate.Follow sets the follow-through orchestrator's round
	// harness and model ([orchestrate.follow]).
	Orchestrate OrchestrationConfig `toml:"orchestrate"`
	// LegacyExpedite is the [expedite] table written before the orchestrator
	// rename. It is read only when [orchestrate.follow] leaves a field empty.
	LegacyExpedite  FollowConfig    `toml:"expedite"`
	Notify          []string        `toml:"notify"`
	Workspace       string          `toml:"-"`
	WorkspacePolicy WorkspaceConfig `toml:"-"`
	Hosts           map[string]Host `toml:"hosts"`
	DefaultHost     string          `toml:"default_host"`
	// Harnesses holds optional per-harness launch settings
	// ([harnesses.NAME]); see HarnessConfig.
	Harnesses map[string]HarnessConfig `toml:"harnesses"`
}

func Expand(s string) string {
	h, _ := os.UserHomeDir()
	if s == "~" {
		return h
	}
	if strings.HasPrefix(s, "~/") {
		return filepath.Join(h, s[2:])
	}
	return s
}
func Load(path string) (Config, error) { return loadConfig(path, "", false) }

// loadTarget validates only the selected host; unrelated routing errors are warnings.
func loadTarget(path, host string) (Config, error) { return loadConfig(path, host, true) }

func loadConfig(path, host string, target bool) (Config, error) {
	c := Config{Workspace: "~/workspace", Cap: 2}
	path = ConfigPath(path)
	if !trace.WindowsPath(path) {
		var err error
		path, err = filepath.Abs(path)
		if err != nil {
			return c, err
		}
	}
	if host == "" && target {
		host, _ = os.Hostname()
	}
	var md toml.MetaData
	var checkout, workspace toml.Primitive
	var e error
	if target {
		var raw struct {
			Fallbacks      FallbackChain             `toml:"fallbacks"`
			Orchestrate    OrchestrationConfig       `toml:"orchestrate"`
			LegacyExpedite FollowConfig              `toml:"expedite"`
			Cap            *int                      `toml:"cap"`
			Classes        map[string]int            `toml:"classes"`
			Admission      Admission                 `toml:"admission"`
			Recovery       RecoveryConfig            `toml:"recovery"`
			Checkout       toml.Primitive            `toml:"checkout"`
			Workspace      toml.Primitive            `toml:"workspace"`
			Hosts          map[string]toml.Primitive `toml:"hosts"`
			Notify         toml.Primitive            `toml:"notify"`
			Validation     toml.Primitive            `toml:"validation"`
			DefaultHost    toml.Primitive            `toml:"default_host"`
			Harnesses      map[string]HarnessConfig  `toml:"harnesses"`
		}
		md, e = toml.DecodeFile(path, &raw)
		if e == nil {
			c.Admission = raw.Admission
			c.Recovery = raw.Recovery
			c.Classes = raw.Classes
			c.Fallbacks, c.Orchestrate, c.LegacyExpedite = raw.Fallbacks, raw.Orchestrate, raw.LegacyExpedite
			c.Harnesses = raw.Harnesses
			if raw.Cap != nil {
				c.Cap = *raw.Cap
			}
			checkout, workspace = raw.Checkout, raw.Workspace
			c.Hosts = map[string]Host{}
			for n, primitive := range raw.Hosts {
				var h Host
				err := md.PrimitiveDecode(primitive, &h)
				if err != nil {
					if n == host {
						return c, configDecodeError(err)
					}
					fmt.Fprintf(os.Stderr, "warning: invalid host %s: %v\n", n, err)
					continue
				}
				c.Hosts[n] = h
			}
		}
	} else {
		var raw struct {
			*Config
			Checkout  toml.Primitive `toml:"checkout"`
			Workspace toml.Primitive `toml:"workspace"`
		}
		raw.Config = &c
		md, e = toml.DecodeFile(path, &raw)
		checkout, workspace = raw.Checkout, raw.Workspace
	}
	if e != nil {
		return c, configDecodeError(e)
	}
	hasCheckout := md.IsDefined("checkout")
	switch {
	case md.Type("workspace") == "String":
		var root string
		if err := md.PrimitiveDecode(workspace, &root); err != nil {
			return c, fmt.Errorf("invalid checkout configuration")
		}
		if root != "" {
			c.Workspace = root
		}
	case md.IsDefined("workspace"):
		if hasCheckout {
			return c, fmt.Errorf("cannot specify both [checkout] and [workspace] in dispatch.toml")
		}
		checkout, hasCheckout = workspace, true
	}
	if hasCheckout {
		if err := md.PrimitiveDecode(checkout, &c.WorkspacePolicy); err != nil {
			return c, fmt.Errorf("invalid checkout configuration")
		}
		if err := c.WorkspacePolicy.validate(); err != nil {
			return c, err
		}
		if c.WorkspacePolicy.Root != "" {
			c.Workspace = c.WorkspacePolicy.Root
		}
	}
	if target {
		host = legacyTargetHost(c.Hosts, host)
		if !md.IsDefined("cap") {
			if own := c.Hosts[host]; own.Cap > 0 {
				c.Cap = own.Cap
				fmt.Fprintf(os.Stderr, "note: move hosts.%s.cap to top-level cap in the target default config\n", host)
			} else {
				fmt.Fprintln(os.Stderr, "warning: no legacy target cap found; using default cap; set top-level cap in the target default config")
			}
		}
	}
	if err := harness.CheckEffort(c.Validation.Harness, c.Validation.Effort); err != nil {
		return c, fmt.Errorf("validation: %w", err)
	}
	for _, chain := range []FallbackChain{c.Fallbacks, c.Orchestrate.Fallbacks, c.Orchestrate.Follow.Fallbacks, c.LegacyExpedite.Fallbacks} {
		if err := chain.validate(); err != nil {
			return c, err
		}
	}
	if c.Cap < 1 {
		return c, fmt.Errorf("cap must be at least 1")
	}
	for class, n := range c.Classes {
		if !ValidLabel(class) || n < 1 {
			return c, fmt.Errorf("classes.%s must name a valid class with a cap of at least 1", class)
		}
	}
	for _, host := range c.Hosts {
		if (host.Driver != "" && host.Driver != "sandbox") || (host.Mode != "" && host.Mode != "sandbox") {
			return c, fmt.Errorf("dispatch host driver and mode must be sandbox when set")
		}
	}
	if err := checkHarnesses(c.Harnesses); err != nil {
		return c, err
	}
	if err := c.Recovery.validate(); err != nil {
		return c, err
	}
	for _, key := range md.Keys() {
		if len(key) >= 3 && key[0] == "hosts" && key[2] == "admission" {
			return c, fmt.Errorf("%s is unsupported; move policy to top-level [admission] in the target default config", key)
		}
	}
	for _, key := range md.Undecoded() {
		if target && (key[0] == "notify" || key[0] == "validation" || key[0] == "default_host") {
			continue
		}
		if target && len(key) > 1 && key[0] == "hosts" && key[1] != host {
			fmt.Fprintf(os.Stderr, "warning: unknown config key %s\n", key)
			continue
		}
		return c, fmt.Errorf("unknown config key: %s", key)
	}
	for n, h := range c.Hosts {
		if (!target && !ValidLabel(n)) || h.Cap < 0 || (!h.Local && h.SSH == "") {
			if target && n != host {
				fmt.Fprintf(os.Stderr, "warning: invalid host %s\n", n)
				continue
			}
			return c, fmt.Errorf("invalid host %s", n)
		}
		if strings.HasPrefix(h.SSH, "-") {
			if target && n != host {
				fmt.Fprintf(os.Stderr, "warning: invalid ssh target for %s\n", n)
				continue
			}
			return c, fmt.Errorf("invalid ssh target")
		}
	}
	for n, h := range c.Hosts {
		if h.ConfigPath != "" && !filepath.IsAbs(Expand(h.ConfigPath)) && !trace.WindowsPath(h.ConfigPath) {
			h.ConfigPath = filepath.Join(filepath.Dir(path), h.ConfigPath)
		}
		c.Hosts[n] = h
	}
	if !target && c.DefaultHost != "" {
		if _, ok := c.Hosts[c.DefaultHost]; !ok {
			return c, fmt.Errorf("unknown default_host %s", c.DefaultHost)
		}
	}
	return c, nil
}

// Root is where run records live: HEV_ORDERS_DIR, else ~/.hev/orders, or the
// legacy ~/dispatch on a machine that has it and no ~/.hev/orders (see
// internal/hevpaths).
func Root() string { return hevpaths.Dir(hevpaths.Orders) }

// ConfigPath resolves the flag, environment and default in one place.
func ConfigPath(path string) string {
	if path == "" {
		path = os.Getenv("HEV_DISPATCH_CONFIG")
		if path == "" {
			path = Expand("~/.config/hev/dispatch.toml")
		}
	}

	return Expand(path)
}

// Keep filesystem errors intact: callers use os.IsNotExist for optional configs.
func configDecodeError(err error) error {
	if !strings.Contains(err.Error(), ".env") {
		return err
	}
	return fmt.Errorf("hosts.NAME.env must be a list of environment names, e.g. env = [\"CUSTOM_KEY\"], not a table: %w", err)
}

// legacyTargetHost resolves machine identity independently of order-name syntax.
func legacyTargetHost(hosts map[string]Host, hostname string) string {
	var names []string
	var local string
	locals := 0
	for name, h := range hosts {
		names = append(names, name)
		if h.Local {
			local = name
			locals++
		}
	}
	if locals == 1 {
		return local
	}
	sort.Strings(names)
	for _, candidate := range []string{hostname, strings.SplitN(hostname, ".", 2)[0]} {
		for _, name := range names {
			if strings.EqualFold(name, candidate) {
				return name
			}
		}
	}
	return ""
}
