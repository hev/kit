package choose

import (
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/harness"
	"github.com/hev/kit/internal/layerenv"
)

type Config struct {
	Enabled    bool     `toml:"enabled"`
	Endpoint   string   `toml:"endpoint"`
	TokenEnv   string   `toml:"token_env"`
	TokenFile  string   `toml:"token_file"`
	Candidates []string `toml:"candidates"`
	Rules      string   `toml:"rules"`
	Fallback   string   `toml:"fallback"`
	Timeout    string   `toml:"timeout"`
}

var modelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:+-]{0,127}$`)

func Candidate(value string) (name, model, effort string, valid bool) {
	name, rest, hasModel := strings.Cut(value, "/")
	model, effort, hasEffort := strings.Cut(rest, "/")
	_, supported := harness.DispatchFor(name)
	return name, model, effort, supported &&
		(!hasModel || (model != "auto" && modelID.MatchString(model))) &&
		(!hasEffort || (effort != "" && harness.CheckEffort(name, effort) == nil))
}

func (c Config) duration() (time.Duration, error) {
	if c.Timeout == "" {
		return 10 * time.Second, nil
	}
	d, err := time.ParseDuration(c.Timeout)
	if err != nil || d <= 0 || d > time.Minute {
		return 0, errors.New("choose.timeout must be a positive duration no greater than 60s")
	}
	return d, nil
}

func (c Config) Validate() error {
	u, err := url.Parse(c.Endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.Path != "/v1/choose" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("choose.endpoint must be an HTTP or HTTPS URL to /v1/choose without credentials, query, or fragment")
	}
	if _, err := c.duration(); err != nil {
		return err
	}
	if len(c.Candidates) == 0 {
		return errors.New("choose.candidates must contain at least one candidate")
	}
	for _, value := range c.Candidates {
		if _, _, _, ok := Candidate(value); !ok {
			return errors.New("choose.candidates contains an invalid harness, model or effort (persistent requires codex)")
		}
	}
	if c.Fallback != "" {
		if _, _, _, ok := Candidate(c.Fallback); !ok {
			return errors.New("choose.fallback must be a valid harness[/model[/effort]] (persistent requires codex)")
		}
	}
	return nil
}

func load() (Config, string, error) {
	var file struct {
		Choose *Config `toml:"choose"`
		Kit    struct {
			Key string `toml:"key"`
		} `toml:"kit"`
	}
	md, err := toml.DecodeFile(layerenv.ConfigPath(), &file)
	if os.IsNotExist(err) {
		return Config{}, "", nil
	}
	if err != nil {
		return Config{}, "", errors.New("cannot read choose configuration")
	}
	for _, field := range md.Undecoded() {
		if len(field) > 0 && field[0] == "choose" {
			return Config{}, "", errors.New("unknown setting in choose configuration")
		}
	}
	if file.Choose == nil {
		return Config{}, "", nil
	}
	if md.IsDefined("choose", "timeout") && file.Choose.Timeout == "" {
		return Config{}, "", errors.New("choose.timeout must be a positive duration no greater than 60s")
	}
	if err := file.Choose.Validate(); err != nil {
		return Config{}, "", err
	}
	key := ""
	if strings.HasPrefix(file.Kit.Key, "hev_") {
		key = file.Kit.Key
	}
	return *file.Choose, key, nil
}

// Load reads the operator configuration and prepares its client.
func Load() (*Client, error) {
	cfg, key, err := load()
	if err != nil {
		return nil, err
	}
	return &Client{Config: cfg, signedInKey: key}, nil
}
