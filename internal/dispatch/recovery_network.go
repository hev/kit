package dispatch

import (
	"context"
	"net"
	"net/url"
	"os"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/layerenv"
	"github.com/hev/kit/internal/workspace"
)

const recoveryNetworkTimeout = 2 * time.Second

// Injectable so recovery tests never depend on the host's outbound network.
var recoveryNetworkReady = probeRecoveryNetwork

func probeRecoveryNetwork(ctx context.Context) bool {
	endpoint := layerenv.Get("HEVLAYER_ENDPOINT")
	if endpoint == "" {
		// Read only public routing configuration; resolving credentials can block
		// and is unnecessary for a TCP readiness check.
		var cfg struct {
			Layer struct {
				Endpoint string `toml:"endpoint"`
			} `toml:"layer"`
		}
		if data, err := os.ReadFile(workspace.ConfigPath()); err == nil {
			if _, err := toml.Decode(string(data), &cfg); err != nil {
				return false
			}
			endpoint = cfg.Layer.Endpoint
		} else if !os.IsNotExist(err) {
			return false
		}
	}
	if endpoint == "" {
		endpoint = layerenv.HostedEndpoint
	}
	return probeRecoveryEndpoint(ctx, endpoint, recoveryNetworkTimeout, (&net.Dialer{}).DialContext)
}

func probeRecoveryEndpoint(ctx context.Context, endpoint string, timeout time.Duration, dial func(context.Context, string, string) (net.Conn, error)) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return false
	}
	port := u.Port()
	if port == "" {
		switch u.Scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			return false
		}
	}
	ctx, cancel := context.WithTimeout(ctx, min(timeout, recoveryNetworkTimeout))
	defer cancel()
	conn, err := dial(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
