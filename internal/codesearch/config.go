package codesearch

import (
	"errors"
	"github.com/BurntSushi/toml"
	"os"
)

// Config is explicit local eligibility, not authority. Layer independently
// binds every write/query context to its authenticated caller's admission.
type Config struct {
	Enabled     bool       `toml:"enabled"`
	NoUpload    bool       `toml:"no_upload"`
	WorkspaceID string     `toml:"workspace_id"`
	HostID      string     `toml:"host_id"`
	Worktrees   []Worktree `toml:"worktrees"`
}
type Worktree struct {
	Root       string   `toml:"root"`
	RepoID     string   `toml:"repo_id"`
	WorktreeID string   `toml:"worktree_id"`
	Untracked  []string `toml:"untracked"`
	Withdraw   bool     `toml:"withdraw"`
}

func Load(path string) (Config, error) {
	var doc struct {
		Code Config `toml:"code"`
	}
	if _, e := os.Stat(path); os.IsNotExist(e) {
		return doc.Code, nil
	}
	if _, e := toml.DecodeFile(path, &doc); e != nil {
		return Config{}, errors.New("code configuration invalid")
	}
	if len(doc.Code.Worktrees) > 32 {
		return Config{}, errors.New("code worktree limit exceeded")
	}
	return doc.Code, nil
}
