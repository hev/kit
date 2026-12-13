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

const (
	snapshotTTL  = 15 * time.Minute
	refreshAfter = 2 * time.Minute
)

type Publisher struct {
	Client     Client
	StateDir   string
	ConfigPath string
}

type snapshot struct {
	Version    int     `json:"version"`
	Context    Scope   `json:"context"`
	BaseSHA    string  `json:"base_sha"`
	Branch     *string `json:"branch"`
	SessionID  string  `json:"session_id,omitempty"`
	Files      []File  `json:"files"`
	Complete   bool    `json:"complete"`
	Withdraw   bool    `json:"withdraw,omitempty"`
	Generation uint64  `json:"generation"`
	ObservedAt int64   `json:"observed_at"`
	ExpiresAt  int64   `json:"expires_at"`
}

type acknowledgement struct {
	Version    int    `json:"version"`
	Generation uint64 `json:"generation"`
	Accepted   *int   `json:"accepted_files"`
}

// A single durable high-water mark permits pruning expired and withdrawn
// contexts without ever reusing a generation. The receipt retains only what a
// withdrawal needs, even if the checkout is no longer accessible.
type ledger struct {
	Generation uint64             `json:"generation"`
	Active     map[string]receipt `json:"active"`
}

type receipt struct {
	Context     Scope  `json:"context"`
	BaseSHA     string `json:"base_sha"`
	RootHash    string `json:"root_hash"`
	Destination string `json:"destination"`
	Owner       string `json:"owner"`
	Digest      string `json:"digest"`
	Attempt     int64  `json:"attempt"`
}

func (p Publisher) ledgerPath() string { return filepath.Join(p.StateDir, "generations.json") }

func (p Publisher) load() (*ledger, error) {
	l := &ledger{Active: make(map[string]receipt)}
	b, err := readBounded(p.ledgerPath(), 128<<10)
	if os.IsNotExist(err) {
		return l, nil
	}
	if err != nil || json.Unmarshal(b, l) != nil || l.Active == nil || len(l.Active) > 2*maxWorktrees || l.Generation == 0 {
		return nil, ErrUnavailable
	}
	for id, r := range l.Active {
		if !r.Context.valid() || !objectID(r.BaseSHA) || id != r.id() || !objectID(r.Owner) {
			return nil, ErrUnavailable
		}
		if time.Since(time.Unix(r.Attempt, 0)) >= snapshotTTL {
			delete(l.Active, id)
		}
	}
	return l, nil
}

func (r receipt) id() string {
	raw, _ := json.Marshal(r.Context)
	return digest(append(raw, r.Destination...))
}

// When Git cannot resolve a sibling, only retire a receipt if neither its
// root nor its effective tuple could still be configured. The default
// worktree ID is the hash of the exact root, even for linked checkouts.
func (cfg Config) removed(r receipt) bool {
	for _, w := range cfg.Worktrees {
		if !filepath.IsAbs(w.Root) || filepath.Clean(w.Root) != w.Root {
			return false
		}
		root := digest([]byte(w.Root))
		if root == r.RootHash {
			return false
		}
		id := w.WorktreeID
		if id == "" {
			id = root
		}
		if id == r.Context.WorktreeID && (w.RepoID == "" || w.RepoID == r.Context.RepoID) {
			return false
		}
	}
	return true
}

func (p Publisher) save(l *ledger) error {
	raw, err := json.Marshal(l)
	if err != nil || platformops.WriteFileAtomic(p.ledgerPath(), raw, 0600) != nil {
		return ErrUnavailable
	}
	return nil
}

func (p Publisher) Cycle(ctx context.Context, cfg Config) error {
	if !cfg.Enabled {
		return nil
	}
	if !validID(cfg.WorkspaceID) || !validID(cfg.HostID) || len(cfg.Worktrees) > maxWorktrees {
		return errPolicy
	}
	if platformops.MkdirAll(p.StateDir, 0700) != nil {
		return ErrUnavailable
	}
	release, err := platformops.LockPath(filepath.Join(p.StateDir, "publish.lock"), true)
	if err != nil {
		return ErrUnavailable
	}
	defer release()
	l, err := p.load()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	// A user may run multiple configurations against the same gateway
	// under one HOME. Keep one sequence and lock, but only let the owner
	// retire its own entries. An atomic config rewrite preserves ownership.
	configPath, err := filepath.Abs(p.ConfigPath)
	if err != nil {
		return errPolicy
	}
	owner := digest([]byte(configPath))
	destination := digest([]byte(p.Client.Endpoint))
	owned := func(r receipt) bool {
		return r.Owner == owner && r.Destination == destination &&
			r.Context.WorkspaceID == cfg.WorkspaceID && r.Context.HostID == cfg.HostID
	}
	withdraw := make(map[string]bool)
	for _, w := range cfg.Worktrees {
		if w.Withdraw {
			withdraw[digest([]byte(w.Root))] = true
		}
	}

	// Revocation does not require a readable Git directory or any file bytes.
	// Always drain explicit withdrawals before attempting potentially slow scans.
	var failure error
	for _, r := range l.Active {
		if !owned(r) {
			continue
		}
		if cfg.NoUpload || withdraw[r.RootHash] {
			if err := p.withdraw(ctx, cfg, l, r); err != nil {
				failure = err
			}
		}
	}
	if cfg.NoUpload {
		return failure
	}

	entries, bindErr := cfg.bindings(ctx)
	if bindErr != nil && bindErr != ErrScan {
		return bindErr
	}
	// A removed or rebound entry can only withdraw from its original target.
	active := make(map[Scope]bool)
	for _, entry := range entries {
		active[entry.Scope] = true
	}
	for _, r := range l.Active {
		if owned(r) && !active[r.Context] && !withdraw[r.RootHash] && (bindErr == nil || cfg.removed(r)) {
			if err := p.withdraw(ctx, cfg, l, r); err != nil {
				failure = err
			}
		}
	}
	if bindErr != nil {
		return bindErr
	}
	for _, entry := range entries {
		if entry.Withdraw {
			continue
		}
		r := receipt{
			Context: entry.Scope, BaseSHA: entry.Local.BaseSHA, RootHash: digest([]byte(entry.Root)),
			Destination: destination, Owner: owner,
		}
		if old, ok := l.Active[r.id()]; ok && !owned(old) {
			failure = errPolicy
			continue
		}
		if err := p.one(ctx, cfg, entry, l, r); err != nil {
			// A scan failure leaves the previous generation visible until expiry
			// and never prevents independent worktrees from making progress.
			failure = err
		}
	}
	return failure
}

func (p Publisher) withdraw(ctx context.Context, cfg Config, l *ledger, r receipt) error {
	req := snapshot{Version: 1, Context: r.Context, BaseSHA: r.BaseSHA, Complete: true, Withdraw: true, Files: []File{}}
	return p.send(ctx, cfg, l, r, req, "")
}

func (p Publisher) one(ctx context.Context, cfg Config, entry binding, l *ledger, r receipt) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	files, err := Scan(ctx, entry.Root, entry.Untracked)
	if err != nil {
		return err
	}
	// Opaque keys do not necessarily match a provider pattern. Exclude
	// the actual credential even when it appears as an unlabelled literal.
	if p.Client.Key == "" || p.Client.containsKey(entry.Scope.WorkspaceID, entry.Scope.RepoID, entry.Scope.HostID,
		entry.Scope.WorktreeID, entry.SessionID, entry.Local.Branch) {
		return ErrUnavailable
	}
	eligible := files[:0]
	for _, file := range files {
		if !p.Client.containsKey(file.Content, file.Path) {
			eligible = append(eligible, file)
		}
	}
	current, err := cfg.resolve(ctx, entry.Worktree)
	if err != nil || entry.Local != current.Local || entry.Scope != current.Scope {
		return ErrScan
	}
	req := snapshot{
		Version: 1, Context: entry.Scope, BaseSHA: entry.Local.BaseSHA, SessionID: entry.SessionID,
		Files: eligible, Complete: true,
	}
	if !entry.Local.Detached {
		req.Branch = &entry.Local.Branch
	}
	manifest, err := json.Marshal(req)
	if err != nil || len(manifest) > MaxSnapshotBytes {
		return ErrScan
	}
	hash := digest(manifest)
	old, ok := l.Active[r.id()]
	if age := time.Since(time.Unix(old.Attempt, 0)); ok && old.Digest == hash && old.RootHash == r.RootHash && age >= 0 && age < refreshAfter {
		return nil
	}
	if !ok && len(l.Active) >= 2*maxWorktrees {
		return errors.New("code publication receipt limit reached")
	}
	if err := p.send(ctx, cfg, l, r, req, hash); err != nil {
		return err
	}
	if entry.SessionID != "" {
		// Enrolled sessions count even if they never invoke search.
		Record(p.StateDir, entry.SessionID, Counters{Publications: 1})
	}
	return nil
}

func (p Publisher) send(ctx context.Context, cfg Config, l *ledger, r receipt, req snapshot, hash string) error {
	if p.ConfigPath != "" && !cfg.Current(p.ConfigPath) {
		return errPolicy
	}
	if ctx.Err() != nil || l.Generation == ^uint64(0) {
		return ErrUnavailable
	}
	// Reserve before I/O. Clear the old digest on any ambiguous outcome so
	// reverting bytes after a lost acknowledgement cannot suppress a repair.
	l.Generation++
	now := time.Now()
	req.Generation, req.ObservedAt, req.ExpiresAt = l.Generation, now.Unix(), now.Add(snapshotTTL).Unix()
	r.Attempt, r.Digest = req.ObservedAt, ""
	l.Active[r.id()] = r
	if err := p.save(l); err != nil {
		return err
	}
	var ack acknowledgement
	if p.Client.Post(ctx, "/v2/git/snapshots", req, &ack) != nil ||
		ack.Version != 1 || ack.Generation != req.Generation || ack.Accepted == nil || *ack.Accepted != len(req.Files) {
		return ErrUnavailable
	}
	if req.Withdraw {
		delete(l.Active, r.id())
	} else {
		r.Digest = hash
		l.Active[r.id()] = r
	}
	return p.save(l)
}
