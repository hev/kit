package sandbox

import (
	"errors"
	"gopkg.in/ini.v1"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

// RemoteConfig describes only the immutable snapshot remote; credentials use
// the AWS provider chain and are never part of snapshot metadata.
type RemoteConfig struct {
	Bucket string `toml:"s3_bucket"`
	Prefix string `toml:"s3_prefix"`
	Region string `toml:"s3_region"`
}

func LoadRemoteConfig() (RemoteConfig, error) {
	var cfg struct {
		Sandbox RemoteConfig `toml:"sandbox"`
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return RemoteConfig{}, errors.New("sandbox: cannot locate remote config")
	}
	b, err := boundedConfig(filepath.Join(home, ".hev", "config.toml"))
	if err != nil && !os.IsNotExist(err) {
		return RemoteConfig{}, errors.New("sandbox: cannot read remote config")
	}
	if len(b) > 1<<20 {
		return RemoteConfig{}, errors.New("sandbox: remote config exceeds limit")
	}
	if len(b) > 0 {
		if _, err = toml.Decode(string(b), &cfg); err != nil {
			return RemoteConfig{}, errors.New("sandbox: invalid remote config")
		}
	}
	c := cfg.Sandbox
	for key, dst := range map[string]*string{"HEV_SANDBOX_S3_BUCKET": &c.Bucket, "HEV_SANDBOX_S3_PREFIX": &c.Prefix, "HEV_SANDBOX_S3_REGION": &c.Region} {
		if v, ok := os.LookupEnv(key); ok {
			*dst = v
		}
	}
	if c.Region == "" {
		c.Region = os.Getenv("AWS_REGION")
	}
	if c.Region == "" {
		c.Region = os.Getenv("AWS_DEFAULT_REGION")
	}
	if c.Region == "" && c.Bucket != "" {
		path := os.Getenv("AWS_CONFIG_FILE")
		if path == "" {
			path = filepath.Join(home, ".aws", "config")
		}
		raw, e := boundedConfig(path)
		if e != nil && !os.IsNotExist(e) {
			return c, errors.New("sandbox: cannot read AWS region config")
		}
		if len(raw) > 0 {
			file, e := ini.Load(raw)
			if e != nil {
				return c, errors.New("sandbox: invalid AWS region config")
			}
			profile := os.Getenv("AWS_PROFILE")
			if profile == "" {
				profile = "default"
			}
			section := profile
			if profile != "default" {
				section = "profile " + profile
			}
			c.Region = file.Section(section).Key("region").String()
		}
	}
	return c.normalized()
}

var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
var regionName = regexp.MustCompile(`^[a-z0-9-]{1,63}$`)

func (c RemoteConfig) normalized() (RemoteConfig, error) {
	if c.Bucket != "" && (!bucketName.MatchString(c.Bucket) || net.ParseIP(c.Bucket) != nil || strings.Contains(c.Bucket, "..") || strings.Contains(c.Bucket, ".-") || strings.Contains(c.Bucket, "-.") || strings.HasPrefix(c.Bucket, "xn--") || strings.HasPrefix(c.Bucket, "sthree-") || strings.HasPrefix(c.Bucket, "amzn-s3-demo-") || strings.HasSuffix(c.Bucket, "-s3alias") || strings.HasSuffix(c.Bucket, "--ol-s3") || strings.HasSuffix(c.Bucket, ".mrap") || strings.HasSuffix(c.Bucket, "--x-s3") || strings.HasSuffix(c.Bucket, "--table-s3")) {
		return c, errors.New("sandbox: invalid S3 bucket")
	}
	if c.Prefix == "" {
		c.Prefix = "sandboxes/"
	}
	if len(c.Prefix) > 512 || strings.HasPrefix(c.Prefix, "/") || strings.Contains(c.Prefix, "\\") {
		return c, errors.New("sandbox: invalid S3 prefix")
	}
	parts := strings.Split(c.Prefix, "/")
	clean := []string{}
	for _, p := range parts {
		if p == "" {
			continue
		}
		if Component(p) != nil {
			return c, errors.New("sandbox: invalid S3 prefix")
		}
		clean = append(clean, p)
	}
	if len(clean) == 0 {
		return c, errors.New("sandbox: invalid S3 prefix")
	}
	c.Prefix = strings.Join(clean, "/") + "/"
	if c.Region != "" && !regionName.MatchString(c.Region) {
		return c, errors.New("sandbox: invalid S3 region")
	}
	return c, nil
}

func boundedConfig(path string) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if e != nil {
		return nil, errors.New("sandbox: cannot read config")
	}
	if len(b) > 1<<20 {
		return nil, errors.New("sandbox: config exceeds limit")
	}
	return b, nil
}
