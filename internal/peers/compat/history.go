package compat

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/hev/kit/internal/hevpaths"
	"github.com/hev/kit/internal/workspace"
)

// HistoryOwner is deliberately narrower than inbox inspection. The caller must
// descend from a live pane, even when it supplies a runtime token or TMUX_PANE.
type HistoryOwner struct {
	Host, Session, Epoch string
}

var historyLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func BoundHistoryOwner(ctx context.Context, scope Scope) (HistoryOwner, bool) {
	for _, key := range []string{"PEERS_FROM", "PEERS_HOST_LABEL", "HEV_PEERS_STATE", "PEERS_NO_SELF", "HEV_PEERS_UNTAGGED_ROLE"} {
		if _, set := os.LookupEnv(key); set {
			return HistoryOwner{}, false
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return HistoryOwner{}, false
	}
	p := &P{home: home, stateDir: hevpaths.ResolveHome(home, hevpaths.Peers).Dir, listing: ctx, err: io.Discard}
	role, err := loadUntaggedRole(home)
	if err != nil || !p.cutoverReady() {
		return HistoryOwner{}, false
	}
	p.untagged = role
	host := p.selfLabel()
	if !historyLabel.MatchString(host) || !scope.Workspace.AllowsHost(host) {
		return HistoryOwner{}, false
	}
	up := p.ps().ancestors(os.Getpid())
	fields := []string{"#{pane_id}", "#{session_name}", "#{pane_pid}", "#{pane_current_path}", "#{@peers-role}", "#{pid}:#{session_id}:#{session_created}", "#{@peers-inbox}", SessionWorkspaceField}
	var mine *Row
	for _, f := range p.tmuxFields(splitNL, fields, "list-panes", "-a") {
		if len(f) != len(fields) {
			return HistoryOwner{}, false
		}
		pid, err := strconv.Atoi(f[2])
		if err != nil || !intIn(up, pid) {
			continue
		}
		if mine != nil || !historyLabel.MatchString(f[1]) || f[6] != "on" || f[5] == "" || f[0] == "" || !filepath.IsAbs(f[3]) {
			return HistoryOwner{}, false
		}
		mine = &Row{ID: f[0], Session: f[1], PID: pid, Cwd: f[3], Role: p.resolveRole(f[1], f[4]), TmuxIdentity: f[5], SessionWorkspace: f[7]}
	}
	if mine == nil || !participates(mine.Role) || !scope.AllowsLocal(mine) || dispatchRun(mine.Session) != "" || p.managedRecord(mine.Session) != nil {
		return HistoryOwner{}, false
	}
	owner := (workspace.Config{Workspaces: scope.Workspaces}).DirectoryOwner(mine.Cwd, true)
	if owner != scope.Workspace.Name {
		return HistoryOwner{}, false
	}
	if pane, ok := os.LookupEnv("TMUX_PANE"); ok && pane != mine.ID {
		return HistoryOwner{}, false
	}
	epoch := p.paneIncarnation(mine)
	if !tokenRE.MatchString(epoch) || p.tokenRevoked([]*Row{mine}) || !p.inboxOn(mine.Session) {
		return HistoryOwner{}, false
	}
	return HistoryOwner{host, mine.Session, epoch}, true
}

// HistorySnapshot never locks delivery. A simultaneous append may be absent
// until the next invocation. Refuse links, special files and torn snapshots.
func (o HistoryOwner) HistorySnapshot() ([]byte, []byte, bool) {
	home, err := os.UserHomeDir()
	if err != nil || !historyLabel.MatchString(o.Session) {
		return nil, nil, false
	}
	dir := filepath.Join(hevpaths.ResolveHome(home, hevpaths.Peers).Dir, "inbox")
	real, err := filepath.EvalSymlinks(dir)
	if os.IsNotExist(err) {
		return nil, nil, true
	}
	if err != nil || real != dir {
		return nil, nil, false
	}
	read := func(suffix string) ([]byte, bool) {
		path := filepath.Join(dir, o.Session+".jsonl"+suffix)
		st, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil, true
		}
		const maxBytes = 4 << 20
		if err != nil || !st.Mode().IsRegular() || st.Size() > maxBytes {
			return nil, false
		}
		file, err := os.Open(path)
		if err != nil {
			return nil, false
		}
		defer file.Close()
		actual, err := file.Stat()
		if err != nil || !os.SameFile(st, actual) {
			return nil, false
		}
		b, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
		return b, err == nil && len(b) <= maxBytes && (len(b) == 0 || b[len(b)-1] == '\n')
	}
	receipts, ok := read(".receipts.jsonl")
	if !ok {
		return nil, nil, false
	}
	messages, ok := read("")
	return messages, receipts, ok
}
