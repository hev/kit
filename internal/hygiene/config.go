// Package hygiene implements bounded host disk-pressure and cache hygiene for hevd.
package hygiene

import (
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	DefaultEvery         = 6 * time.Hour
	MinEvery             = 15 * time.Minute
	DefaultMinFreeGB     = 40
	DefaultCompactAfter  = 24 * time.Hour
	DefaultPruneTmpAfter = 24 * time.Hour
	// DefaultPruneOrdersAfter is the retention for mirrored terminal runs.
	DefaultPruneOrdersAfter = "14d"
	// DefaultPruneDockerAfter is the age below which Docker containers, build
	// cache and images are kept by the system pass.
	DefaultPruneDockerAfter  = 24 * time.Hour
	defaultPruneRunningAfter = "6h"
	BytesPerGiB              = uint64(1 << 30)
)

// Config holds the [hygiene] section of ~/.hev/config.toml.
type Config struct {
	PruneTraces       bool   `toml:"prune_traces" json:"prune_traces"`
	PruneTracesAfter  string `toml:"prune_traces_after" json:"prune_traces_after"`
	Enabled           bool   `toml:"enabled" json:"enabled"`
	Every             string `toml:"every" json:"every"`
	MinFreeGB         *int   `toml:"min_free_gb,omitempty" json:"min_free_gb"`
	CompactAfter      string `toml:"compact_after" json:"compact_after"`
	PruneTmpAfter     string `toml:"prune_tmp_after" json:"prune_tmp_after"`
	ThinAPFSSnapshots *bool  `toml:"thin_apfs_snapshots,omitempty" json:"thin_apfs_snapshots"`

	// PruneOrders deletes whole run directories of done or closed runs that
	// this host's hevd has mirrored, once older than PruneOrdersAfter (at
	// least 24h; days such as 14d). It defaults on and never deletes an
	// unmirrored run.
	PruneOrders      *bool  `toml:"prune_orders,omitempty" json:"prune_orders"`
	PruneOrdersAfter string `toml:"prune_orders_after,omitempty" json:"prune_orders_after"`

	// SystemHelper is the absolute path of a fixed, root-owned wrapper that an
	// unprivileged pass runs through `sudo -n` to reach the system/Docker pass.
	SystemHelper string `toml:"system_helper,omitempty" json:"system_helper,omitempty"`
	// PruneDockerAfter keeps Docker containers, build cache and images younger
	// than this Go duration.
	PruneDockerAfter     string   `toml:"prune_docker_after,omitempty" json:"prune_docker_after"`
	DockerDFTimeout      string   `toml:"docker_df_timeout,omitempty" json:"docker_df_timeout"`
	PruneVolumePrefixes  []string `toml:"prune_volume_prefixes,omitempty" json:"prune_volume_prefixes,omitempty"`
	RegistryGCContainers []string `toml:"registry_gc_containers,omitempty" json:"registry_gc_containers,omitempty"`

	// PruneUnlabeledNamedVolumes opts in to pruning unused named volumes that
	// are not labeled hev.persistent=true.
	PruneUnlabeledNamedVolumes bool `toml:"prune_unlabeled_named_volumes,omitempty" json:"prune_unlabeled_named_volumes"`

	// PruneRunningPrefixes opts in to removing stale running containers by name.
	PruneRunningPrefixes []string `toml:"prune_running_prefixes,omitempty" json:"prune_running_prefixes,omitempty"`
	PruneRunningAfter    string   `toml:"prune_running_after,omitempty" json:"prune_running_after"`

	every            time.Duration
	compactAfter     time.Duration
	pruneTmpAfter    time.Duration
	pruneDockerAfter time.Duration
	minFreeGB        int
}

// systemHelperPattern is the only character set a system_helper path may use:
// no whitespace, quotes or shell metacharacters.
var systemHelperPattern = regexp.MustCompile(`^/[A-Za-z0-9._+/-]+$`)

var runningPrefixPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*-$`)

// ValidateSystemHelper reports whether p is an acceptable system_helper path:
// absolute, clean, free of ".." segments, whitespace and shell metacharacters.
func ValidateSystemHelper(p string) error {
	const msg = "hygiene.system_helper must be a clean absolute path without whitespace, \"..\" or shell metacharacters"
	if !systemHelperPattern.MatchString(p) || path.Clean(p) != p || p == "/" {
		return errors.New(msg)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." {
			return errors.New(msg)
		}
	}
	return nil
}

// DefaultConfig returns the default opt-in hygiene configuration.
func DefaultConfig() Config {
	minFree := DefaultMinFreeGB
	thin := runtime.GOOS == "darwin"
	pruneOrders := true
	return Config{
		Enabled:           false,
		PruneTracesAfter:  "336h",
		PruneOrders:       &pruneOrders,
		PruneOrdersAfter:  DefaultPruneOrdersAfter,
		Every:             "6h",
		MinFreeGB:         &minFree,
		CompactAfter:      "24h",
		PruneTmpAfter:     "24h",
		ThinAPFSSnapshots: &thin,
		PruneDockerAfter:  "24h",
		DockerDFTimeout:   "2m",
		PruneRunningAfter: defaultPruneRunningAfter,
		every:             DefaultEvery,
		compactAfter:      DefaultCompactAfter,
		pruneTmpAfter:     DefaultPruneTmpAfter,
		pruneDockerAfter:  DefaultPruneDockerAfter,
		minFreeGB:         DefaultMinFreeGB,
	}
}

// Load reads and validates the [hygiene] table from path. A missing file returns DefaultConfig.
func Load(path string) (Config, error) {
	var file struct {
		Hygiene *Config `toml:"hygiene"`
	}
	md, err := toml.DecodeFile(path, &file)
	if os.IsNotExist(err) {
		return DefaultConfig(), nil
	}
	if err != nil {
		var parse toml.ParseError
		if errors.As(err, &parse) {
			return Config{}, fmt.Errorf("invalid hygiene configuration at line %d", parse.Position.Line)
		}
		return Config{}, errors.New("could not read hygiene configuration")
	}
	for _, key := range md.Undecoded() {
		if len(key) > 1 && key[0] == "hygiene" {
			return Config{}, errors.New("unknown field in [hygiene]")
		}
	}
	if file.Hygiene == nil {
		return DefaultConfig(), nil
	}
	cfg := *file.Hygiene
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate fills defaults for unset fields and validates all bounds.
func (c *Config) Validate() error {
	if c.PruneTracesAfter == "" {
		c.PruneTracesAfter = "336h"
	}
	if d, err := traceDuration(c.PruneTracesAfter); err != nil || d < 24*time.Hour {
		return errors.New("hygiene.prune_traces_after must be a duration of at least 24h (or days, e.g. 14d)")
	}
	if c.PruneOrders == nil {
		on := true
		c.PruneOrders = &on
	}
	if c.PruneOrdersAfter == "" {
		c.PruneOrdersAfter = DefaultPruneOrdersAfter
	}
	if d, err := traceDuration(c.PruneOrdersAfter); err != nil || d < 24*time.Hour {
		return errors.New("hygiene.prune_orders_after must be a duration of at least 24h (or days, e.g. 14d)")
	}
	if c.Every == "" {
		c.Every = "6h"
		c.every = DefaultEvery
	} else {
		d, err := time.ParseDuration(c.Every)
		if err != nil || d < MinEvery {
			return errors.New("hygiene.every must be a Go duration of at least 15m")
		}
		c.every = d
	}

	if c.MinFreeGB == nil {
		v := DefaultMinFreeGB
		c.MinFreeGB = &v
		c.minFreeGB = v
	} else {
		if *c.MinFreeGB < 0 {
			return errors.New("hygiene.min_free_gb must be nonnegative")
		}
		c.minFreeGB = *c.MinFreeGB
	}

	if c.CompactAfter == "" {
		c.CompactAfter = "24h"
		c.compactAfter = DefaultCompactAfter
	} else {
		d, err := time.ParseDuration(c.CompactAfter)
		if err != nil || d <= 0 {
			return errors.New("hygiene.compact_after must be a positive Go duration")
		}
		c.compactAfter = d
	}

	if c.PruneTmpAfter == "" {
		c.PruneTmpAfter = "24h"
		c.pruneTmpAfter = DefaultPruneTmpAfter
	} else {
		d, err := time.ParseDuration(c.PruneTmpAfter)
		if err != nil || d <= 0 {
			return errors.New("hygiene.prune_tmp_after must be a positive Go duration")
		}
		c.pruneTmpAfter = d
	}

	if c.PruneDockerAfter == "" {
		c.PruneDockerAfter = "24h"
		c.pruneDockerAfter = DefaultPruneDockerAfter
	} else {
		d, err := time.ParseDuration(c.PruneDockerAfter)
		if err != nil || d <= 0 {
			return errors.New("hygiene.prune_docker_after must be a positive Go duration")
		}
		c.pruneDockerAfter = d
	}

	if c.DockerDFTimeout == "" {
		c.DockerDFTimeout = "2m"
	}
	if d, err := time.ParseDuration(c.DockerDFTimeout); err != nil || d < 10*time.Second || d > 10*time.Minute {
		return errors.New("hygiene.docker_df_timeout must be a Go duration between 10s and 10m")
	}
	if !validDockerNames(c.PruneVolumePrefixes, 32) {
		return errors.New("hygiene.prune_volume_prefixes must contain at most 32 valid Docker name prefixes")
	}
	if !validDockerNames(c.RegistryGCContainers, 8) {
		return errors.New("hygiene.registry_gc_containers must contain at most 8 valid Docker container names")
	}

	for _, prefix := range c.PruneRunningPrefixes {
		if !runningPrefixPattern.MatchString(prefix) {
			return errors.New("hygiene.prune_running_prefixes must contain only Docker name prefixes ending in a hyphen")
		}
	}
	if c.PruneRunningAfter == "" {
		c.PruneRunningAfter = defaultPruneRunningAfter
	}
	if len(c.PruneRunningPrefixes) > 0 {
		if d, err := time.ParseDuration(c.PruneRunningAfter); err != nil || d <= 0 {
			return errors.New("hygiene.prune_running_after must be a positive Go duration")
		}
	}

	if c.SystemHelper != "" {
		if err := ValidateSystemHelper(c.SystemHelper); err != nil {
			return err
		}
	}

	if c.ThinAPFSSnapshots == nil {
		thin := runtime.GOOS == "darwin"
		c.ThinAPFSSnapshots = &thin
	}
	return nil
}

func (c Config) PruneDockerAfterDuration() time.Duration {
	if c.pruneDockerAfter > 0 {
		return c.pruneDockerAfter
	}
	if d, err := time.ParseDuration(c.PruneDockerAfter); err == nil && d > 0 {
		return d
	}
	return DefaultPruneDockerAfter
}

func (c Config) EveryDuration() time.Duration {
	if c.every > 0 {
		return c.every
	}
	if d, err := time.ParseDuration(c.Every); err == nil && d >= MinEvery {
		return d
	}
	return DefaultEvery
}

func (c Config) CompactAfterDuration() time.Duration {
	if c.compactAfter > 0 {
		return c.compactAfter
	}
	if d, err := time.ParseDuration(c.CompactAfter); err == nil && d > 0 {
		return d
	}
	return DefaultCompactAfter
}

func (c Config) PruneTmpAfterDuration() time.Duration {
	if c.pruneTmpAfter > 0 {
		return c.pruneTmpAfter
	}
	if d, err := time.ParseDuration(c.PruneTmpAfter); err == nil && d > 0 {
		return d
	}
	return DefaultPruneTmpAfter
}

func (c Config) MinFreeGBValue() int {
	if c.MinFreeGB != nil {
		return *c.MinFreeGB
	}
	return c.minFreeGB
}

func (c Config) MinFreeBytes() uint64 {
	gb := c.MinFreeGBValue()
	if gb <= 0 {
		return 0
	}
	return uint64(gb) * BytesPerGiB
}

func (c Config) ShouldThinAPFS(osName string) bool {
	if osName != "darwin" {
		return false
	}
	if c.ThinAPFSSnapshots == nil {
		return true
	}
	return *c.ThinAPFSSnapshots
}

func validDockerNames(names []string, limit int) bool {
	if len(names) > limit {
		return false
	}
	for _, name := range names {
		if !validDockerName(name) {
			return false
		}
	}
	return true
}

// traceDuration also accepts whole days, with overflow checked by ParseDuration.
func traceDuration(value string) (time.Duration, error) {
	if strings.HasSuffix(value, "d") {
		days, err := strconv.ParseUint(strings.TrimSuffix(value, "d"), 10, 32)
		if err != nil {
			return 0, err
		}
		value = strconv.FormatUint(days*24, 10) + "h"
	}
	return time.ParseDuration(value)
}

func (c Config) PruneTracesAfterDuration() time.Duration {
	d, err := traceDuration(c.PruneTracesAfter)
	if err != nil || d < 24*time.Hour {
		return 336 * time.Hour
	}
	return d
}

// PruneOrdersEnabled reports whether hygiene prunes mirrored terminal runs.
func (c Config) PruneOrdersEnabled() bool { return c.PruneOrders == nil || *c.PruneOrders }

// PruneOrdersAfterDuration is the retention for mirrored terminal runs.
func (c Config) PruneOrdersAfterDuration() time.Duration {
	d, err := traceDuration(c.PruneOrdersAfter)
	if err != nil || d < 24*time.Hour {
		return 14 * 24 * time.Hour
	}
	return d
}
