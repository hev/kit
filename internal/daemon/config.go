package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/codesearch"
	"github.com/hev/kit/internal/layerenv"
	"github.com/hev/kit/internal/platformops"
	"github.com/hev/kit/internal/skillsources"
	"github.com/hev/kit/internal/trace"
	"github.com/hev/kit/internal/update"
	"github.com/hev/kit/internal/version"
	"github.com/hev/kit/internal/workspace"
)

const defaultLayerNamespace = "hev-traces"

type Config struct {
	captureTargets []captureTarget
	workspaces     workspace.Config
	bootstrapFile  *string

	ConfigPath string

	// Layer archive target.
	LayerEndpoint  string `json:"HEVLAYER_ENDPOINT"`
	LayerAPIKey    string `json:"HEVLAYER_API_KEY"`
	LayerNamespace string `json:"HEVLAYER_NAMESPACE"`
	// LayerStore names the store kind behind the endpoint for
	// layer.ResolveCapabilities. Empty is the hosted lane.
	LayerStore string `json:"HEVLAYER_STORE"`

	// ArchiveDir is where traces are kept as files when there is no Layer
	// key ([archive] dir; HEV_ARCHIVE_DIR wins). Empty is ~/.hev/traces (or a legacy ~/.hev/archive).
	ArchiveDir string

	// Local is the stack `hev up` owns.
	Local LocalConfig

	Kit    *KitConfig `json:"-"`
	Invite *InviteConfig

	// S3
	ActiveBucket   string
	Buckets        []BucketConfig
	S3Endpoint     string
	S3Bucket       string
	S3Key          string
	S3Secret       string
	S3SessionToken string
	S3Region       string
	S3Profile      string

	// Scan
	ScanInterval time.Duration
	ScanRoots    []string

	// Capture policy
	UnknownProjectPolicy        string
	CaptureInstructions         bool
	CaptureInstructionsExplicit bool
	CaptureRedact               bool
	CaptureRawAPIBodies         bool
	CaptureToolContent          bool
	// CaptureImages keeps the bytes of images in transcripts in the host's
	// blob store under the archive directory ([capture] images;
	// HEVD_CAPTURE_IMAGES wins). On by default. Off still writes markers and
	// metadata, and always disables uploads.
	CaptureImages bool
	// SyncImages separately opts signed-in hevd into new image uploads.
	SyncImages bool

	// Identity
	Host   string
	GHUser string

	// Ledger
	LedgerDir string

	// Legacy envelope spool, read by migration.
	SpoolPath string

	// Claude Code raw API body files written by OTEL_LOG_RAW_API_BODIES=file:<dir>.
	ClaudeRawBodiesDir string

	// Codex CLI rollout JSONL files written under ~/.codex/sessions.
	CodexSessionsDir string
	PiSessionsDir    string
	// OpenCode's data directory, holding opencode.db.
	OpenCodeDataDir string
	// Antigravity CLI (agy) data directory, holding brain/ and conversation_summaries.db.
	AgyDataDir string
}

type BucketConfig struct {
	Name            string `toml:"name"`
	Endpoint        string `toml:"endpoint"`
	Bucket          string `toml:"bucket"`
	Region          string `toml:"region"`
	Key             string `toml:"key"`
	Secret          string `toml:"secret"`
	SessionToken    string `toml:"session_token"`
	AccessKeyEnv    string `toml:"access_key_env"`
	SecretKeyEnv    string `toml:"secret_key_env"`
	SessionTokenEnv string `toml:"session_token_env"`
	Profile         string `toml:"profile"`
}

// LocalConfig is the `[local]` block: the things about the stack `hev up`
// runs that must not need a recompile — the gateway image and port, the
// dashboard image and port, and the Compose project name. Managed is set once `hev up` has written the block, and is
// what gates the daemon's first scan on gateway health.
type LocalConfig struct {
	Managed   bool
	Image     string
	Port      int
	Project   string
	KitImage  string
	ServePort int
}

const (
	DefaultLocalImage     = "hevlayer/layer-gateway:0.7.3"
	DefaultLocalPort      = 8080
	DefaultLocalProject   = "hev-kit"
	DefaultLocalServePort = 8099
)

// priorLocalImages are gateway images an earlier kit wrote into [local] as
// its default. A config naming one follows this binary's default instead, so
// an upgrade moves the gateway with it. Add the old default here whenever
// DefaultLocalImage changes.
var priorLocalImages = map[string]bool{
	"hevlayer/layer-gateway:edge":  true,
	"hevlayer/layer-gateway:0.6.0": true,
	"hevlayer/layer-gateway:0.7.0": true,
	"hevlayer/layer-gateway:0.7.1": true,
	"hevlayer/layer-gateway:0.7.2": true,
}

// kitImageRepo is where every kit release pushes its dashboard. A config
// naming an image there was written by `hev up` for some release, and the
// dashboard follows this binary instead, so it never pairs with a daemon from
// another release. HEV_LOCAL_KIT_IMAGE still wins.
const kitImageRepo = "hevlayer/kit:"

type localFileConfig struct {
	Image     string `toml:"image"`
	Port      int    `toml:"port"`
	Project   string `toml:"project"`
	KitImage  string `toml:"kit_image"`
	ServePort int    `toml:"serve_port"`
}

type fileConfig struct {
	Code         *codesearch.Config             `toml:"code,omitempty"`
	Kit          *KitConfig                     `toml:"kit,omitempty"`
	KitPrior     *layerConfig                   `toml:"kit_prior,omitempty"`
	Workspaces   map[string]workspace.Workspace `toml:"workspaces,omitempty"`
	Skills       *skillsources.Config           `toml:"skills,omitempty"`
	Invite       *InviteConfig                  `toml:"invite,omitempty"`
	InviteLocal  *layerConfig                   `toml:"invite_local,omitempty"`
	Layer        layerConfig                    `toml:"layer"`
	Archive      *archiveConfig                 `toml:"archive,omitempty"`
	Local        *localFileConfig               `toml:"local,omitempty"`
	ActiveBucket string                         `toml:"active_bucket"`
	Capture      captureConfig                  `toml:"capture"`
	Buckets      []BucketConfig                 `toml:"buckets"`
	// Update is read by internal/update; kept here so a rewrite of the file
	// (hev bucket use) carries it over.
	Update *update.Config `toml:"update,omitempty"`
	// Preserve license settings on config rewrites. License decoding and
	// entitlement are independent of daemon capture configuration.
	License any `toml:"license,omitempty"`
	// Preserve [hygiene] settings on config rewrites.
	Hygiene any `toml:"hygiene,omitempty"`
}

type archiveConfig struct {
	Dir string `toml:"dir,omitempty"`
	// Namespace names the file archive's directory when [layer] names none.
	// It is the files-mode name: a namespace under [layer] says the machine
	// uses hev layer.
	Namespace string `toml:"namespace,omitempty"`
}

type layerConfig struct {
	Endpoint   string  `toml:"endpoint"`
	APIKey     string  `toml:"api_key"`
	APIKeyFile *string `toml:"api_key_file"`
	Namespace  string  `toml:"namespace"`
	Store      string  `toml:"store,omitempty"`
}

type captureConfig struct {
	Targets            []targetConfig `toml:"targets,omitempty"`
	Instructions       *bool          `toml:"instructions,omitempty"`
	Redact             *bool          `toml:"redact,omitempty"`
	RedactSalt         string         `toml:"redact_salt,omitempty"`
	ScanInterval       string         `toml:"scan_interval"`
	ScanRoots          []string       `toml:"scan_roots"`
	RawAPIBodies       *bool          `toml:"raw_api_bodies"`
	ToolContent        *bool          `toml:"tool_content"`
	SyncImages         bool           `toml:"sync_images,omitempty"`
	Images             *bool          `toml:"images,omitempty"`
	UnknownProject     string         `toml:"unknown_project"`
	ClaudeRawBodiesDir string         `toml:"claude_raw_bodies_dir"`
	CodexSessionsDir   string         `toml:"codex_sessions_dir"`
	PiSessionsDir      string         `toml:"pi_sessions_dir"`
	OpenCodeDataDir    string         `toml:"opencode_data_dir"`
	AgyDataDir         string         `toml:"agy_data_dir"`
}

func LoadConfig() (*Config, error) { return loadConfig(false) }

func loadConfig(forDaemon bool) (*Config, error) {
	layerenv.WarnDeprecated(os.Stderr)
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("home dir: %w", err)
	}

	hostname, _ := os.Hostname()

	hevDir := home + "/.hev"

	c := &Config{
		ConfigPath:     DefaultConfigPath(),
		LayerNamespace: defaultLayerNamespace,
		Local: LocalConfig{
			Image:     DefaultLocalImage,
			Port:      DefaultLocalPort,
			Project:   DefaultLocalProject,
			KitImage:  version.KitImage(),
			ServePort: DefaultLocalServePort,
		},

		ActiveBucket: "local",
		Buckets: []BucketConfig{{
			Name:     "local",
			Endpoint: "http://localhost:9000",
			Bucket:   "hev-loop-raw",
			Key:      "loop",
			Secret:   "hev-loop-homelab",
		}},
		S3Endpoint: "http://localhost:9000",
		S3Bucket:   "hev-loop-raw",
		S3Key:      "loop",
		S3Secret:   "hev-loop-homelab",
		S3Region:   "us-east-1",

		ScanRoots:            []string{"~/workspace"},
		UnknownProjectPolicy: "allow",
		CaptureInstructions:  true,
		CaptureRedact:        true,
		CaptureRawAPIBodies:  false,
		CaptureToolContent:   false,
		CaptureImages:        true,

		Host:      envOr("HEVD_HOST", hostname),
		GHUser:    envOr("HEVD_GH_USER", resolveGHUser()),
		LedgerDir: envOr("HEVD_DATA_DIR", hevDir),

		SpoolPath:          envOr("HEV_SPOOL_PATH", hevDir+"/spool/envelopes.jsonl"),
		ClaudeRawBodiesDir: envOr("HEV_CLAUDE_RAW_BODIES_DIR", hevDir+"/claude-code/raw-api-bodies"),
		PiSessionsDir:      envOr("HEV_PI_SESSIONS_DIR", home+"/.pi/agent/sessions"),
		CodexSessionsDir:   envOr("HEV_CODEX_SESSIONS_DIR", home+"/.codex/sessions"),
		OpenCodeDataDir:    trace.DefaultOpenCodeRoot(),
		AgyDataDir:         trace.DefaultAgyRoot(),
	}

	if err := applyConfigFile(c, forDaemon); err != nil {
		return nil, err
	}
	if err := applyEnvOverrides(c); err != nil {
		return nil, err
	}
	if err := c.applyActiveBucket(); err != nil {
		return nil, err
	}
	c.expandPaths()

	if c.ScanInterval == 0 {
		c.ScanInterval = 5 * time.Minute
	}
	return c, nil
}

func DefaultConfigPath() string { return layerenv.ConfigPath() }

func DefaultConfigText() string {
	return `# hev kit daemon configuration.
# Env vars still override these values when present.

# With no Layer API key, traces are kept in files under ~/.hev/traces.
# An endpoint or namespace under [layer] says this machine uses hev layer:
# kit then refuses to fall back to files when it finds no key. To use hev
# layer, run "hev up" with HEVLAYER_API_KEY exported, or uncomment:
#
# [layer]
# endpoint = "https://aws-us-east-1.hevlayer.com"
# api_key_file = "layer.key" # relative to this config, hevd only
# namespace = "hev-traces"

[capture]
scan_interval = "5m"
# Signed-in hevd only. Upload newly captured images after their blocks sync.
# sync_images = false
`
}

func WriteDefaultConfig(force bool) (string, error) {
	path := DefaultConfigPath()
	if !force {
		if _, err := os.Stat(path); err == nil {
			return path, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	if err := platformops.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	text := DefaultConfigText()
	if force {
		var previous fileConfig
		if _, err := os.Stat(path); err == nil {
			if _, err := toml.DecodeFile(path, &previous); err != nil {
				return "", err
			}
			// Resetting endpoint defaults must not silently rotate the fingerprint identity.
			if previous.Capture.RedactSalt != "" {
				text += "redact_salt = " + strconv.Quote(previous.Capture.RedactSalt) + "\n"
			}
			if previous.Capture.Redact != nil {
				text += "redact = " + strconv.FormatBool(*previous.Capture.Redact) + "\n"
			}
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	return path, platformops.WriteFileAtomic(path, []byte(text), 0o600)
}

func SetActiveBucket(name string) (string, error) {
	path := DefaultConfigPath()
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if _, err := WriteDefaultConfig(false); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	// Validate bucket definitions using the usual typed config.
	var fc fileConfig
	if _, err := toml.Decode(string(raw), &fc); err != nil {
		return "", fmt.Errorf("read config %s: %w", path, err)
	}
	found := false
	for _, bucket := range fc.Buckets {
		if bucket.Name == name {
			found = true
			break
		}
	}
	if !found {
		return "", fmt.Errorf("bucket %q not found in %s", name, path)
	}
	// Update the full document so independently loaded settings such as cron,
	// cluster and notifications survive a bucket change.
	var doc map[string]any
	if _, err := toml.Decode(string(raw), &doc); err != nil {
		return "", fmt.Errorf("read bucket configuration: %w", err)
	}
	doc["active_bucket"] = name
	data, err := tomlBytes(doc)
	if err != nil {
		return "", err
	}
	if err := platformops.WriteFileAtomic(path, data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func applyConfigFile(c *Config, forDaemon bool) error {
	if c.ConfigPath == "" {
		return nil
	}
	raw, err := os.ReadFile(c.ConfigPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read config %s: %w", c.ConfigPath, err)
	}

	var fc fileConfig
	md, err := toml.Decode(string(raw), &fc)
	if err != nil {
		return fmt.Errorf("read config %s: invalid TOML or daemon settings", c.ConfigPath)
	}
	if forDaemon && (fc.Layer.APIKeyFile != nil || usableLegacyKey(fc.Layer.APIKey)) {
		checked, err := platformops.ReadPrivateFile(c.ConfigPath, 1<<20)
		if err != nil || !bytes.Equal(checked, raw) {
			return errors.New("hevd: protect the Layer configuration file before starting capture. On Unix, use chmod 600 and check ancestor directory permissions. On Windows, disable ACL inheritance on the config and its parent directory and allow only the daemon account, SYSTEM and Administrators.")
		}
	}
	if md.IsDefined("projects") {
		fmt.Fprintln(os.Stderr, "warning: [projects] is ignored (it never filtered capture); remove it")
	}
	if fc.Layer.Endpoint != "" {
		c.LayerEndpoint = fc.Layer.Endpoint
	}
	c.bootstrapFile = fc.Layer.APIKeyFile
	if fc.Layer.APIKey != "" {
		c.LayerAPIKey = fc.Layer.APIKey
	}
	if fc.Layer.Namespace != "" {
		c.LayerNamespace = fc.Layer.Namespace
	}
	if fc.Layer.Store != "" {
		c.LayerStore = fc.Layer.Store
	}
	c.Kit = fc.Kit
	c.Invite = fc.Invite
	c.workspaces = normalizedWorkspaceOwners(fc.Workspaces)
	c.captureTargets = captureTargets(fc.Capture.Targets, fc.Workspaces, c.Host)
	if fc.Archive != nil && fc.Archive.Namespace != "" && fc.Layer.Namespace == "" {
		c.LayerNamespace = fc.Archive.Namespace
	}
	if fc.Archive != nil {
		c.ArchiveDir = fc.Archive.Dir
	}
	if l := fc.Local; l != nil {
		c.Local.Managed = true
		if l.Image != "" && !priorLocalImages[l.Image] {
			c.Local.Image = l.Image
		}
		if l.Port != 0 {
			c.Local.Port = l.Port
		}
		if l.Project != "" {
			c.Local.Project = l.Project
		}
		if l.KitImage != "" && !strings.HasPrefix(l.KitImage, kitImageRepo) {
			c.Local.KitImage = l.KitImage
		}
		if l.ServePort != 0 {
			c.Local.ServePort = l.ServePort
		}
	}
	if fc.ActiveBucket != "" {
		c.ActiveBucket = fc.ActiveBucket
	}
	if fc.Capture.ScanInterval != "" {
		d, err := time.ParseDuration(fc.Capture.ScanInterval)
		if err != nil {
			return fmt.Errorf("parse capture.scan_interval=%q: %w", fc.Capture.ScanInterval, err)
		}
		c.ScanInterval = d
	}
	if len(fc.Capture.ScanRoots) > 0 {
		c.ScanRoots = fc.Capture.ScanRoots
	}
	if fc.Capture.Instructions != nil {
		c.CaptureInstructions = *fc.Capture.Instructions
		c.CaptureInstructionsExplicit = true
	}
	if fc.Capture.Redact != nil {
		c.CaptureRedact = *fc.Capture.Redact
	}
	if fc.Capture.RawAPIBodies != nil {
		c.CaptureRawAPIBodies = *fc.Capture.RawAPIBodies
	}
	if fc.Capture.ToolContent != nil {
		c.CaptureToolContent = *fc.Capture.ToolContent
	}
	c.SyncImages = fc.Capture.SyncImages
	if fc.Capture.Images != nil {
		c.CaptureImages = *fc.Capture.Images
	}
	if fc.Capture.UnknownProject != "" {
		c.UnknownProjectPolicy = fc.Capture.UnknownProject
	}
	if fc.Capture.ClaudeRawBodiesDir != "" {
		c.ClaudeRawBodiesDir = fc.Capture.ClaudeRawBodiesDir
	}
	if fc.Capture.PiSessionsDir != "" && os.Getenv("HEV_PI_SESSIONS_DIR") == "" {
		c.PiSessionsDir = fc.Capture.PiSessionsDir
	}
	if fc.Capture.OpenCodeDataDir != "" && os.Getenv("HEV_OPENCODE_DATA_DIR") == "" {
		c.OpenCodeDataDir = fc.Capture.OpenCodeDataDir
	}
	if fc.Capture.AgyDataDir != "" && os.Getenv("HEV_AGY_DATA_DIR") == "" {
		c.AgyDataDir = fc.Capture.AgyDataDir
	}
	if fc.Capture.CodexSessionsDir != "" {
		c.CodexSessionsDir = fc.Capture.CodexSessionsDir
	}
	if len(fc.Buckets) > 0 {
		c.Buckets = fc.Buckets
	}
	return nil
}

func applyEnvOverrides(c *Config) error {
	for _, key := range []string{"HEVD_PROJECT_ALLOW", "HEVD_PROJECT_DENY"} {
		if _, set := os.LookupEnv(key); set {
			fmt.Fprintf(os.Stderr, "warning: %s is ignored (it never filtered capture); remove it\n", key)
		}
	}
	if v := layerenv.Get("HEVLAYER_ENDPOINT"); v != "" {
		c.LayerEndpoint = v
	}
	if v := layerenv.Get("HEVLAYER_API_KEY"); v != "" {
		c.LayerAPIKey = v
	}
	if v := layerenv.Get("HEVLAYER_STORE"); v != "" {
		c.LayerStore = v
	}
	if c.LayerEndpoint == "" && layerenv.Get("HEVLAYER_API_KEY") != "" {
		c.LayerEndpoint = layerenv.HostedEndpoint
	}
	if v := layerenv.Get("HEVLAYER_NAMESPACE"); v != "" {
		c.LayerNamespace = v
	}
	if v := os.Getenv("HEV_LOCAL_IMAGE"); v != "" {
		c.Local.Image = v
	}
	if v := os.Getenv("HEV_LOCAL_PROJECT"); v != "" {
		c.Local.Project = v
	}
	if v := os.Getenv("HEV_LOCAL_KIT_IMAGE"); v != "" {
		c.Local.KitImage = v
	}
	for env, dst := range map[string]*int{"HEV_LOCAL_PORT": &c.Local.Port, "HEV_LOCAL_SERVE_PORT": &c.Local.ServePort} {
		if v := os.Getenv(env); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 || n > 65535 {
				return fmt.Errorf("parse %s=%q: not a TCP port", env, v)
			}
			*dst = n
		}
	}
	if v := os.Getenv("HEVD_ACTIVE_BUCKET"); v != "" {
		c.ActiveBucket = v
	}
	if v := os.Getenv("HEVD_SCAN_ROOTS"); v != "" {
		c.ScanRoots = splitList(v)
	}
	if v := os.Getenv("HEVD_UNKNOWN_PROJECT"); v != "" {
		c.UnknownProjectPolicy = v
	}
	if v := os.Getenv("HEVD_CAPTURE_RAW_API_BODIES"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("parse HEVD_CAPTURE_RAW_API_BODIES=%q: %w", v, err)
		}
		c.CaptureRawAPIBodies = b
	}
	if v := os.Getenv("HEVD_CAPTURE_TOOL_CONTENT"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("parse HEVD_CAPTURE_TOOL_CONTENT=%q: %w", v, err)
		}
		c.CaptureToolContent = b
	}
	if v := os.Getenv("HEVD_SYNC_IMAGES"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return errors.New("invalid HEVD_SYNC_IMAGES setting")
		}
		c.SyncImages = b
	}
	if v := os.Getenv("HEVD_CAPTURE_IMAGES"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("parse HEVD_CAPTURE_IMAGES=%q: %w", v, err)
		}
		c.CaptureImages = b
	}
	if v := os.Getenv("HEVD_S3_ENDPOINT"); v != "" {
		c.S3Endpoint = v
	}
	if v := os.Getenv("HEVD_S3_BUCKET"); v != "" {
		c.S3Bucket = v
	}
	if v := os.Getenv("HEVD_S3_KEY"); v != "" {
		c.S3Key = v
	}
	if v := os.Getenv("HEVD_S3_SECRET"); v != "" {
		c.S3Secret = v
	}
	if v := os.Getenv("HEVD_S3_SESSION_TOKEN"); v != "" {
		c.S3SessionToken = v
	}
	if v := os.Getenv("HEVD_S3_REGION"); v != "" {
		c.S3Region = v
	}
	if v := os.Getenv("AWS_PROFILE"); v != "" {
		c.S3Profile = v
	}

	intervalStr := os.Getenv("HEVD_SCAN_INTERVAL")
	if intervalStr != "" {
		d, err := time.ParseDuration(intervalStr)
		if err != nil {
			return fmt.Errorf("parse HEVD_SCAN_INTERVAL=%q: %w", intervalStr, err)
		}
		c.ScanInterval = d
	}
	return nil
}

func (c *Config) applyActiveBucket() error {
	if len(c.Buckets) == 0 {
		return nil
	}

	var selected *BucketConfig
	if c.ActiveBucket != "" {
		for i := range c.Buckets {
			if c.Buckets[i].Name == c.ActiveBucket {
				selected = &c.Buckets[i]
				break
			}
		}
		if selected == nil {
			return fmt.Errorf("active bucket %q not found in config", c.ActiveBucket)
		}
	} else {
		selected = &c.Buckets[0]
		c.ActiveBucket = selected.Name
	}

	if selected.Endpoint != "" && os.Getenv("HEVD_S3_ENDPOINT") == "" {
		c.S3Endpoint = selected.Endpoint
	}
	if selected.Bucket != "" && os.Getenv("HEVD_S3_BUCKET") == "" {
		c.S3Bucket = selected.Bucket
	}
	if selected.Region != "" && os.Getenv("HEVD_S3_REGION") == "" {
		c.S3Region = selected.Region
	}
	if os.Getenv("HEVD_S3_KEY") == "" {
		c.S3Key = valueOrEnv(selected.Key, selected.AccessKeyEnv, "")
	}
	if os.Getenv("HEVD_S3_SECRET") == "" {
		c.S3Secret = valueOrEnv(selected.Secret, selected.SecretKeyEnv, "")
	}
	if os.Getenv("HEVD_S3_SESSION_TOKEN") == "" {
		c.S3SessionToken = valueOrEnv(selected.SessionToken, selected.SessionTokenEnv, "")
	}
	if selected.Profile != "" && os.Getenv("AWS_PROFILE") == "" {
		c.S3Profile = selected.Profile
	}
	// When the active bucket defines its own credentials (static keys or env
	// references) and does not specify a profile, drop any inherited
	// AWS_PROFILE — otherwise an ambient profile from the user's shell would
	// hijack credential resolution and bypass the bucket's explicit keys.
	bucketHasStaticCreds := selected.Key != "" || selected.Secret != "" ||
		selected.SessionToken != "" || selected.AccessKeyEnv != "" ||
		selected.SecretKeyEnv != "" || selected.SessionTokenEnv != ""
	if bucketHasStaticCreds && selected.Profile == "" {
		c.S3Profile = ""
	}
	return nil
}

func (c *Config) expandPaths() {
	c.ScanRoots = expandPathList(c.ScanRoots)
	c.ClaudeRawBodiesDir = expandPath(c.ClaudeRawBodiesDir)
	c.PiSessionsDir = expandPath(c.PiSessionsDir)
	c.CodexSessionsDir = expandPath(c.CodexSessionsDir)
	c.OpenCodeDataDir = expandPath(c.OpenCodeDataDir)
	c.AgyDataDir = expandPath(c.AgyDataDir)
	c.LedgerDir = expandPath(c.LedgerDir)
	c.SpoolPath = expandPath(c.SpoolPath)
	if v := os.Getenv("HEV_ARCHIVE_DIR"); v != "" {
		c.ArchiveDir = v
	}
	c.ArchiveDir = expandPath(c.ArchiveDir)
}

func valueOrEnv(value, envName, fallback string) string {
	if envName != "" {
		if v := os.Getenv(envName); v != "" {
			return v
		}
	}
	if value != "" {
		return value
	}
	return fallback
}

// resolveGHUser shells out to `gh config get -h github.com user`, which reads
// the locally cached login from ~/.config/gh/hosts.yml without making a network
// call. Returns "" silently when gh is missing, unauthenticated, or slow.
func resolveGHUser() string {
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", "config", "get", "-h", "github.com", "user")
	// Keep this background lookup read-only. gh telemetry can spawn a
	// detached child that inherits HOME and writes after gh has exited.
	cmd.Env = append(cmd.Environ(), "GH_TELEMETRY=disabled", "GH_NO_UPDATE_NOTIFIER=1")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func splitList(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func expandPathList(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, expandPath(value))
	}
	return out
}

func expandPath(p string) string {
	if p == "" || p == "~" {
		if p == "" {
			return ""
		}
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return p
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
