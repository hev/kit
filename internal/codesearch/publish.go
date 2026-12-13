package codesearch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/hev/kit/internal/platformops"
)

// Publisher keeps at most 32 opaque generation counters and manifest hashes.
// Changed content is sent only when the full eligible manifest changes; a
// heartbeat refreshes unchanged snapshots before their bounded TTL expires.
type Publisher struct {
	Client   Client
	StateDir string
}
type publicationState struct {
	Generation uint64 `json:"generation"`
	Digest     string `json:"digest"`
	Sent       int64  `json:"sent"`
}

func (p Publisher) Cycle(ctx context.Context, cfg Config) error {
	if !cfg.Enabled {
		return nil
	}
	if cfg.WorkspaceID == "" || cfg.HostID == "" || len(cfg.Worktrees) > 32 {
		return ErrUnavailable
	}
	if e := os.MkdirAll(p.StateDir, 0700); e != nil {
		return ErrUnavailable
	}
	release, e := platformops.LockPath(filepath.Join(p.StateDir, "publish.lock"), true)
	if e != nil {
		return ErrUnavailable
	}
	defer release()
	statePath := filepath.Join(p.StateDir, "generations.json")
	states := map[string]publicationState{}
	if b, e := os.ReadFile(statePath); e == nil {
		if len(b) > 32768 || json.Unmarshal(b, &states) != nil {
			return ErrUnavailable
		}
	} else if !os.IsNotExist(e) {
		return ErrUnavailable
	}
	if len(states) > 32 {
		return ErrUnavailable
	}
	active := map[string]bool{}
	for _, w := range cfg.Worktrees {
		ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		e = p.one(ctx, cfg, w, states, active, statePath)
		cancel()
		if e != nil {
			return e
		}
	}
	// Removed entries must be explicitly withdrawn before removing config; never
	// prune a counter that could allow a generation replay for the same context.
	return nil
}
func (p Publisher) one(ctx context.Context, cfg Config, w Worktree, states map[string]publicationState, active map[string]bool, statePath string) error {
	root, local, e := Discover(ctx, w.Root)
	if e != nil {
		return e
	}
	if w.RepoID != "" {
		local.RepoID = w.RepoID
	}
	if w.WorktreeID != "" {
		local.WorktreeID = w.WorktreeID
	}
	id := digest([]byte(cfg.WorkspaceID + "\x00" + cfg.HostID + "\x00" + local.RepoID + "\x00" + local.WorktreeID))
	active[id] = true
	old := states[id]
	files := []File{}
	withdrawal := w.Withdraw || cfg.NoUpload
	if !withdrawal {
		files, e = Scan(ctx, root, w.Untracked)
		if e != nil {
			return e
		}
	}
	manifest, _ := json.Marshal(struct {
		Context  Context
		Files    []File
		Withdraw bool
	}{local, files, withdrawal})
	hash := digest(manifest)
	if old.Digest == hash && time.Now().Unix()-old.Sent < 120 {
		return nil
	}
	if len(states) >= 32 && old.Generation == 0 {
		return errors.New("code publication state capacity reached")
	}
	generation := old.Generation + 1
	if generation == 0 {
		return ErrUnavailable
	}
	// Reserve durably before sending: a lost acknowledgement never replays a
	// generation. Failed writes leave the server's preceding snapshot intact.
	states[id] = publicationState{Generation: generation, Digest: old.Digest, Sent: old.Sent}
	b, _ := json.Marshal(states)
	if platformops.WriteFileAtomic(statePath, b, 0600) != nil {
		return ErrUnavailable
	}
	now := time.Now().UTC()
	var branch any
	if !local.Detached {
		branch = local.Branch
	}
	request := map[string]any{"version": 1, "context": map[string]string{"workspace_id": cfg.WorkspaceID, "repo_id": local.RepoID, "host_id": cfg.HostID, "worktree_id": local.WorktreeID}, "base_sha": local.BaseSHA, "branch": branch, "generation": generation, "observed_at": now.Unix(), "expires_at": now.Add(15 * time.Minute).Unix(), "files": files, "complete": true, "withdraw": withdrawal}

	if p.Client.Post(ctx, "/v2/git/snapshots", request, nil) != nil {
		return ErrUnavailable
	}
	states[id] = publicationState{generation, hash, now.Unix()}
	b, _ = json.Marshal(states)
	if platformops.WriteFileAtomic(statePath, b, 0600) != nil {
		return ErrUnavailable
	}
	return nil
}
