package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hev/kit/internal/codesearch"
	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/workspace"
)

// The daemon's primary connection is opened once. Reapply the same file and
// environment precedence before using it for newly enabled code publication.
// Neither an old connection nor a credential copied to a new destination is
// safe after a target change.
func codePrimaryCurrent(cfg *Config, active *layer.Client) bool {
	current := &Config{ConfigPath: cfg.ConfigPath, Host: cfg.Host, LayerNamespace: defaultLayerNamespace}
	if active == nil || applyConfigFile(current, true) != nil || applyEnvOverrides(current) != nil ||
		current.Kit.SignedIn() || current.LayerStore != cfg.LayerStore || current.LayerNamespace != cfg.LayerNamespace {
		return false
	}
	endpoint, key, err := LayerWorkIdentityCredentials(current)
	return err == nil && key != "" && key == active.APIKey && strings.TrimRight(endpoint, "/") == active.Endpoint
}

// CodeClient reuses the admitted workspace's Layer transport. A worktree in
// isolated storage must never borrow the primary credential. The wire ID can
// be opaque for the default workspace. A named workspace uses its own name.
func CodeClient(cfg *Config, policy codesearch.Config, selected string, primary *Target) (codesearch.Client, error) {
	deny := codesearch.ErrUnavailable
	owners, err := workspace.Read(cfg.ConfigPath)
	if err != nil || policy.WorkspaceID == "" || policy.HostID == "" {
		return codesearch.Client{}, deny
	}
	name := workspace.Default
	if _, ok := owners.Workspaces[policy.WorkspaceID]; ok {
		name = policy.WorkspaceID
	}
	w, err := owners.Select(name, "code")
	if err != nil || !w.AllowsHost(cfg.Host) || w.Kit != nil {
		return codesearch.Client{}, deny
	}
	if primary == nil {
		cwd, err := os.Getwd()
		if err != nil {
			return codesearch.Client{}, deny
		}
		caller, err := owners.Resolve(selected, cwd)
		if err != nil || caller.Name != name {
			return codesearch.Client{}, deny
		}
	}
	for _, entry := range policy.Worktrees {
		if entry.Withdraw || policy.NoUpload {
			continue
		}
		owner := owners.DirectoryOwner(entry.Root, true)
		if owner != name && !(owner == "" && name == workspace.Default) {
			return codesearch.Client{}, deny
		}
		// Git can track a subtree assigned to a separate Kit workspace.
		// Refuse the enclosing checkout before a complete snapshot or a
		// query can carry data across that boundary, even for archived roots.
		for other, candidate := range owners.Workspaces {
			if other != name && workspace.Contains(entry.Root, candidate.Dir) {
				return codesearch.Client{}, deny
			}
		}
	}
	var target Target
	switch {
	case w.IsolatedStorage():
		target, err = OpenWorkspaceTarget(w, "")
	case primary != nil:
		if !codePrimaryCurrent(cfg, primary.Layer) {
			return codesearch.Client{}, deny
		}
		target = *primary
	case cfg.Kit.SignedIn():
		return codesearch.Client{}, deny
	default:
		target, err = OpenTargetRead(cfg, "")
	}
	if err != nil || target.Layer == nil || target.Retired || target.Kit != nil {
		return codesearch.Client{}, deny
	}
	c := target.Layer
	return codesearch.Client{Endpoint: c.Endpoint, Key: c.APIKey, HTTP: c.HTTP}, nil
}

// Run independently of trace capture so slow Git or gateway requests cannot
// block the dispatch sweep. Reload opt-in policy every cycle without a watcher.
func runCodePublications(ctx context.Context, cfg *Config, primary Target, home string, logger *slog.Logger) {
	ticker := time.NewTicker(cfg.ScanInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		runCodePublication(ctx, cfg, primary, home, logger)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runCodePublication(ctx context.Context, cfg *Config, primary Target, home string, logger *slog.Logger) {
	policy, err := codesearch.Load(cfg.ConfigPath)
	if err != nil {
		logger.Warn("code publication configuration invalid")
		return
	}
	if !policy.Enabled {
		return
	}
	c, err := CodeClient(cfg, policy, "", &primary)
	if err == nil {
		if c.HTTP != nil && (primary.Layer == nil || c.HTTP != primary.Layer.HTTP) {
			defer c.HTTP.CloseIdleConnections()
		}
		p := codesearch.Publisher{Client: c, StateDir: filepath.Join(home, ".hev", "code"), ConfigPath: cfg.ConfigPath}
		err = p.Cycle(ctx, policy)
	}
	if err != nil && ctx.Err() == nil {
		logger.Warn("code publication unavailable or access denied")
	}
}
