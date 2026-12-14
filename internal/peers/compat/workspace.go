package compat

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/hev/kit/internal/hevpaths"
	"github.com/hev/kit/internal/workspace"
)

type Scope struct {
	Workspace  workspace.Selection
	Workspaces map[string]workspace.Workspace
	Enabled    bool
	Dispatch   func(action, name, note string) (string, error)
}

// AllowsPane enforces explicit tags even on hosts with only the default
// workspace. An unconfigured observer (e.g. local counts) has no selection.
func (s Scope) AllowsPane(host string, row *Row) bool {
	if !s.Enabled && (s.Workspace.Name == "" || row.SessionWorkspace == "") {
		return true
	}
	return s.Workspace.AllowsHost(host) && s.AllowsLocal(row)
}

func (s Scope) AllowsLocal(row *Row) bool {
	name := row.Dispatch
	if name == "" && row.Managed == nil && row.Native == nil && factorySession(row.Session) {
		name = dispatchRun(row.Session)
		if name == "" {
			name = row.Session
		}
	}
	if name != "" && filepath.Base(name) == name && name != ".." {
		var meta struct {
			Workspace string `json:"workspace"`
		}
		raw, err := os.ReadFile(filepath.Join(hevpaths.Dir(hevpaths.Orders), name, "meta.json"))
		if err == nil && json.Unmarshal(raw, &meta) == nil && meta.Workspace != "" {
			return meta.Workspace == s.Workspace.Name
		}
	}
	// A picker tag survives directory changes. Never guess from a bare slug
	// or fall back to a directory when a tag is invalid or no longer configured.
	if tag := row.SessionWorkspace; tag != "" {
		w, known := s.Workspaces[tag]
		return workspace.ValidName(tag) && known && !w.Archived && tag == s.Workspace.Name
	}
	var owner string
	for name := range s.Workspaces {
		if len(name) > len(owner) && fohSession(name, row.Session) {
			owner = name
		}
	}
	if owner == "" {
		owner = (workspace.Config{Workspaces: s.Workspaces}).DirectoryOwner(row.Cwd, true)
	}
	if owner == "" {
		owner = workspace.Default
	}
	return owner == s.Workspace.Name
}

func fohSession(name, session string) bool {
	prefix := "foh-" + name
	return session == prefix || strings.HasPrefix(session, prefix+"-")
}
