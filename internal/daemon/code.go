package daemon

import (
	"context"
	"log/slog"
	"path/filepath"

	"github.com/hev/kit/internal/codesearch"
)

// Reload eligibility every cycle so no-upload/withdrawal applies without a
// daemon restart. Errors deliberately contain no local path or remote body.
func runCodePublication(ctx context.Context, cfg *Config, primary Target, home string, logger *slog.Logger) {
	policy, e := codesearch.Load(cfg.ConfigPath)
	if e != nil {
		logger.Warn("code publication configuration invalid")
		return
	}
	if !policy.Enabled {
		return
	}
	key := cfg.LayerAPIKey
	endpoint := cfg.LayerEndpoint
	if primary.Layer != nil {
		key = primary.Layer.APIKey
		endpoint = primary.Layer.Endpoint
	}
	p := codesearch.Publisher{Client: codesearch.Client{Endpoint: endpoint, Key: key}, StateDir: filepath.Join(home, ".hev", "code")}
	if p.Cycle(ctx, policy) != nil {
		logger.Warn("code publication unavailable or access denied")
	}
}
