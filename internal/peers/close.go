package peers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/internal/hostlabel"
	"github.com/hev/kit/internal/peers/compat"
	"github.com/hev/kit/internal/platformops"
	"github.com/hev/kit/internal/redact"
)

const closeTimeout = 5 * time.Second

type CloseResult struct {
	DryRun   bool           `json:"dry_run"`
	Sessions []CloseSession `json:"sessions"`
	Warnings []string       `json:"warnings"`
}

type CloseSession struct {
	Name    string        `json:"name"`
	ID      string        `json:"id"`
	Status  string        `json:"status"`
	Notices []CloseNotice `json:"notices"`
}

type CloseNotice struct {
	Host         string `json:"host"`
	Orchestrator string `json:"orchestrator"`
	Status       string `json:"status"`
}

type closeTarget struct {
	id, name, role, pane, cwd, incarnation string
}

var tmuxSessionID = regexp.MustCompile(`^\$[0-9]+$`)
var tmuxPaneID = regexp.MustCompile(`^%[0-9]+$`)

// CurrentSessionID resolves the caller's current tmux session ID from
// $TMUX_PANE. Outside tmux or when $TMUX_PANE cannot be resolved to an exact
// tmux session ID, it fails closed without guessing a session.
func (e *Engine) CurrentSessionID(ctx context.Context) (string, error) {
	pane := os.Getenv("TMUX_PANE")
	if strings.TrimSpace(pane) == "" {
		return "", errors.New("not inside tmux ($TMUX_PANE is unset); pass a SESSION argument to close a session outside tmux")
	}
	if !tmuxPaneID.MatchString(pane) {
		return "", errors.New("could not resolve current tmux session from $TMUX_PANE; pass a SESSION argument")
	}
	query, cancel := context.WithTimeout(ctx, closeTimeout)
	defer cancel()
	own, err := e.tmux(query, "display-message", "-p", "-t", pane, "#{session_id}")
	if err != nil {
		return "", errors.New("could not resolve current tmux session from $TMUX_PANE; pass a SESSION argument")
	}
	id := strings.TrimSpace(own)
	if !tmuxSessionID.MatchString(id) {
		return "", errors.New("could not resolve current tmux session from $TMUX_PANE; pass a SESSION argument")
	}
	return id, nil
}

func protectedSession(name string) bool {
	return strings.HasPrefix(name, "job-") || strings.HasPrefix(name, "factory-") ||
		strings.Contains(name, "-worker-") || strings.Contains(name, "-gaffer-") ||
		strings.Contains(name, "-foreman-")
}

func (e *Engine) closeSessions(ctx context.Context) ([]closeTarget, error) {
	ctx, cancel := context.WithTimeout(ctx, closeTimeout)
	defer cancel()
	fields := []string{"#{session_id}", "#{session_name}", "#{@peers-role}", "#{pane_id}", "#{pane_current_path}", "#{pid}:#{session_created}"}
	rows, err := compat.ReadTmuxFields(fields, func(format string) (string, error) {
		return e.tmux(ctx, "list-sessions", "-F", format)
	})
	if err != nil {
		return nil, errors.New("could not list local tmux sessions")
	}
	var sessions []closeTarget
	for _, row := range rows {
		if len(row) != len(fields) || !tmuxSessionID.MatchString(row[0]) {
			return nil, errors.New("invalid tmux session inventory")
		}
		sessions = append(sessions, closeTarget{row[0], row[1], row[2], row[3], row[4], row[5]})
	}
	return sessions, nil
}

// Close validates the entire batch before discovering recipients or changing
// anything. It addresses tmux by the resolved session ID throughout.
func (e *Engine) Close(ctx context.Context, args []string, dry bool, scope compat.Scope) (CloseResult, error) {
	result := CloseResult{DryRun: dry, Sessions: []CloseSession{}, Warnings: []string{}}
	if len(args) == 0 {
		return result, errors.New("at least one local tmux session is required")
	}
	for i, arg := range args {
		if strings.TrimSpace(arg) == "" || strings.ContainsAny(arg, "/\x1f") || strings.ContainsFunc(arg, unicode.IsControl) {
			return result, fmt.Errorf("invalid local tmux target at argument %d", i+1)
		}
	}
	sessions, err := e.closeSessions(ctx)
	if err != nil {
		return result, err
	}
	allowed := func(s closeTarget) bool {
		return !scope.Enabled || scope.Workspace.AllowsHost(e.Host) &&
			scope.AllowsLocal(&compat.Row{Session: s.name, Cwd: s.cwd})
	}
	var targets []closeTarget
	seen := map[string]bool{}
	for i, arg := range args {
		id := tmuxSessionID.MatchString(arg)
		idx := slices.IndexFunc(sessions, func(s closeTarget) bool {
			return id && s.id == arg || !id && s.name == arg
		})
		if idx < 0 || !allowed(sessions[idx]) {
			return result, fmt.Errorf("no exact local tmux session for argument %d in the current workspace", i+1)
		}
		s := sessions[idx]
		if protectedSession(s.name) || s.role == "orchestrator" {
			return result, fmt.Errorf("refusing to close machinery session %q", s.name)
		}
		if !seen[s.id] {
			targets = append(targets, s)
			seen[s.id] = true
		}
	}

	if own, err := e.CurrentSessionID(ctx); err == nil {
		idx := slices.IndexFunc(targets, func(s closeTarget) bool { return s.id == own })
		if idx >= 0 {
			self := targets[idx]
			targets = append(slices.Delete(targets, idx, idx+1), self)
		}
	}
	for _, s := range targets {
		result.Sessions = append(result.Sessions, CloseSession{Name: s.name, ID: s.id, Status: "planned", Notices: []CloseNotice{}})
	}
	e.closeHandoffs(ctx, targets, scope, &result)
	if dry {
		return result, nil
	}

	var failures []error
	for i, s := range targets {
		// Recheck the identity and workspace after network calls. A target can
		// disappear or be renamed while its handoff is in flight.
		current, err := e.closeSessions(ctx)
		if err == nil && slices.ContainsFunc(current, func(now closeTarget) bool {
			return now.id == s.id && now.incarnation == s.incarnation && now.name == s.name && allowed(now)
		}) {
			kill, cancel := context.WithTimeout(ctx, closeTimeout)
			_, err = e.tmux(kill, "kill-session", "-t", s.id)
			cancel()
		} else {
			err = errors.New("session changed or disappeared during close")
		}
		if err != nil {
			result.Sessions[i].Status = "failed"
			failures = append(failures, fmt.Errorf("could not close tmux session %q", s.name))
		} else {
			result.Sessions[i].Status = "closed"
		}
	}
	return result, errors.Join(failures...)
}

type closeHost struct {
	label    string
	endpoint hevdnet.Endpoint
	local    bool
}

type closeDelivery struct {
	host   closeHost
	row    dispatch.Row
	target int
	notice int
}

func (e *Engine) closeHandoffs(ctx context.Context, targets []closeTarget, scope compat.Scope, result *CloseResult) {
	coordinators := map[string]bool{}
	for _, s := range targets {
		if compat.WireRole(s.role) == "foh" || s.role == "operator" {
			coordinators[s.name] = true
		}
	}
	if len(coordinators) == 0 {
		return
	}
	query, cancel := context.WithTimeout(ctx, closeTimeout)
	panes, err := e.listPanes(query, false, coordinators)
	cancel()
	if err != nil {
		result.Warnings = append(result.Warnings, "could not inspect coordinator panes for handoff")
		return
	}
	selected := map[string]Peer{}
	for _, p := range panes {
		if p.Agent == "" || (scope.Enabled && !scope.AllowsLocal(&compat.Row{Session: p.Session, Cwd: p.Cwd})) {
			continue
		}
		i := slices.IndexFunc(targets, func(s closeTarget) bool { return s.name == p.Session })
		if selected[p.Session].Pane == "" || p.Pane == targets[i].pane {
			selected[p.Session] = p
		}
	}
	if len(selected) == 0 {
		return
	}

	cfg, err := hevdnet.LoadNetworkConfig("")
	if err != nil {
		result.Warnings = append(result.Warnings, "could not read hevd host configuration")
	}
	hosts := []closeHost{}
	selfConfigured := false
	for label, ep := range cfg.Hosts {
		if !hevdnet.ValidHostName(label) || (scope.Enabled && !scope.Workspace.AllowsHost(label)) {
			continue
		}
		selfConfigured = selfConfigured || hostlabel.Same(e.Host, label)
		hosts = append(hosts, closeHost{label: label, endpoint: ep})
	}
	if !selfConfigured {
		hosts = append(hosts, closeHost{label: e.Host, local: true})
	}
	slices.SortFunc(hosts, func(a, b closeHost) int {
		// If two labels point at the same endpoint, prefer the one with
		// permission to deliver the notice.
		if (a.endpoint.Owner != "") != (b.endpoint.Owner != "") {
			if a.endpoint.Owner != "" {
				return -1
			}
			return 1
		}
		return strings.Compare(a.label, b.label)
	})
	workspaceName := ""
	if scope.Enabled {
		workspaceName = scope.Workspace.Name
	}

	// Each host gets its own deadline. A slow host cannot serialize the
	// discovery of other hosts or prevent their notices from being planned.
	type inventory struct {
		response dispatch.Response
		err      error
	}
	found := make([]inventory, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Go(func() {
			query, cancel := context.WithTimeout(ctx, closeTimeout)
			defer cancel()
			q := dispatch.Request{Action: "orchestrator-owners", WorkspaceName: workspaceName}
			if h.local {
				found[i].response = runDispatchRPC(query, q)
			} else {
				found[i].err = hevdnet.PostJSON(query, nil, h.label, h.endpoint, dispatch.HEVDRPCPath, q, &found[i].response, hevdnet.MaxResponse)
			}
		})
	}
	wg.Wait()

	var deliveries []closeDelivery
	seen := map[[3]string]bool{}
	for i, h := range hosts {
		if found[i].err != nil || found[i].response.Error != "" {
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s: hevd orchestrator discovery failed", h.label))
			continue
		}
		for _, row := range found[i].response.Rows {
			if row.Kind != "orch" || !strings.HasPrefix(row.Name, "o-") || !dispatch.ValidAddress(row.Name) {
				continue
			}
			for j, s := range targets {
				if selected[s.name].Pane == "" || !closeReplyMatches(row.Reply, e.Host, s.name) {
					continue
				}
				key := [3]string{strings.TrimRight(h.endpoint.URL, "/"), row.Name, s.id}
				if seen[key] {
					continue
				}
				seen[key] = true
				notices := &result.Sessions[j].Notices
				deliveries = append(deliveries, closeDelivery{host: h, row: row, target: j, notice: len(*notices)})
				*notices = append(*notices, CloseNotice{h.label, row.Name, "planned"})
			}
		}
	}
	if result.DryRun || len(deliveries) == 0 {
		return
	}

	notes := make(map[int]string)
	for _, d := range deliveries {
		if _, ok := notes[d.target]; !ok {
			s := targets[d.target]
			note, err := e.closeNote(ctx, s, selected[s.name], cfg)
			notes[d.target] = note
			if err != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("%s: could not capture coordinator pane for handoff", s.name))
			}
		}
	}
	outcomes := make([]error, len(deliveries))
	deliver := func(i int, d closeDelivery) {
		query, cancel := context.WithTimeout(ctx, closeTimeout)
		defer cancel()
		s := targets[d.target]
		q := dispatch.Request{Action: "say", Name: d.row.Name, WorkspaceName: workspaceName, Note: notes[d.target], ExpectedReply: d.row.Reply}
		sum := sha256.Sum256([]byte(fmt.Sprintf("owner-closed\x00%s\x00%s\x00%s\x00%s\x00%s", e.Host, s.id, s.incarnation, d.row.Name, d.row.Start.UTC())))
		key := fmt.Sprintf("ik_%x", sum[:16])
		outcomes[i] = d.host.sayClose(query, q, key)
	}
	for i, d := range deliveries {
		if !d.host.local {
			wg.Go(func() { deliver(i, d) })
		}
	}
	for i, d := range deliveries {
		if d.host.local {
			deliver(i, d)
		}
	}
	wg.Wait()
	for i, d := range deliveries {
		notice := &result.Sessions[d.target].Notices[d.notice]
		if err := outcomes[i]; err != nil {
			notice.Status = "unconfirmed"
			result.Warnings = append(result.Warnings, fmt.Sprintf("%s/%s: %s", notice.Host, notice.Orchestrator, err))
		} else {
			notice.Status = "sent"
		}
	}
}

func closeReplyMatches(reply, host, name string) bool {
	h, n, qualified := strings.Cut(reply, "/")
	if qualified {
		return h != "" && hostlabel.Same(h, host) && n == name
	}
	return reply == name
}

func (h closeHost) sayClose(ctx context.Context, q dispatch.Request, key string) error {
	var response dispatch.Response
	if h.local {
		// Reuse the bounded hevd replay journal. Serialize local callers
		// across CLI processes as the in-daemon mutex is process-local.
		s := idempotency()
		if err := os.MkdirAll(s.dir, 0700); err != nil {
			return errors.New("local handoff journal unavailable")
		}
		unlock, err := platformops.LockPath(filepath.Join(s.dir, "peers-close.lock"), true)
		if err != nil {
			return errors.New("local handoff journal unavailable or busy")
		}
		defer unlock()
		rec := idemRecord{Fingerprint: fingerprint("local-owner", q), Action: q.Action, Name: q.Name}
		out, err := s.do(key, rec, closeTimeout, func() dispatch.Response { return runDispatchRPC(ctx, q) })
		if err != nil || !out.Done {
			return errors.New("local handoff delivery unconfirmed")
		}
		response = out.Response
	} else {
		if h.endpoint.Owner == "" {
			return errors.New("hevd owner key is missing")
		}
		headers := map[string]string{dispatch.HEVDOwnerHeader: h.endpoint.Owner, dispatch.HEVDIdempotencyHeader: key}
		err := hevdnet.PostJSONWith(ctx, nil, h.label, h.endpoint, dispatch.HEVDRPCPath, headers, q, &response, hevdnet.MaxResponse)
		if err != nil {
			var he *hevdnet.Error
			if errors.As(err, &he) && he.Status == http.StatusUnauthorized {
				return errors.New("hevd rejected the handoff credentials")
			}
			return errors.New("hevd handoff delivery unconfirmed")
		}
	}
	if response.Error != "" {
		return errors.New("orchestrator did not confirm the handoff")
	}
	return nil
}

var closeLocalPath = regexp.MustCompile(`(?i)(^|[\s="'(])(?:~[/\\]|/(?:[^/\s:]+/)+|[a-z]:[/\\])[^\s"'<>|]*`)
var closeSessionToken = regexp.MustCompile(`^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$`)

func (e *Engine) closeNote(ctx context.Context, s closeTarget, p Peer, cfg hevdnet.NetworkConfig) (string, error) {
	query, cancel := context.WithTimeout(ctx, closeTimeout)
	defer cancel()
	screen, err := e.tmux(query, "capture-pane", "-p", "-S", "-40", "-t", p.Pane)
	note := fmt.Sprintf("[owner-closed] coordinator session %s/%s is closing. Hold replies in checkpoint.md for the next coordinator.\n", e.Host, s.name)
	if id := e.closeTranscriptID(query, p); id != "" {
		note += "Transcript session ID: " + id + "\n"
	}
	if err != nil {
		return note, err
	}
	scrubber, err := redact.New(make([]byte, 32))
	if err != nil {
		return note, err
	}
	// Scrub before clipping so a truncated credential prefix cannot escape.
	for _, ep := range cfg.Hosts {
		for _, value := range []string{ep.Token, ep.Grant, ep.Owner} {
			screen = redact.HideKitKeys(screen, value)
		}
	}
	screen = redact.HideKitKeys(redact.PublicTokens(redact.SlackCredentials(screen)), cfg.Token)
	for _, entry := range os.Environ() {
		key, val, _ := strings.Cut(entry, "=")
		if len(val) >= 8 {
			upper := strings.ToUpper(key)
			if strings.Contains(upper, "KEY") || strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") || strings.Contains(upper, "PASSWORD") {
				screen = strings.ReplaceAll(screen, val, "[redacted]")
			}
		}
	}
	screen, _ = scrubber.Text(screen)
	for _, dir := range []string{p.Cwd, s.cwd} {
		if len(dir) > 1 {
			screen = strings.ReplaceAll(screen, dir, "[path]")
		}
	}
	screen = closeLocalPath.ReplaceAllString(screen, "${1}[path]")
	lines := strings.Split(strings.TrimRight(screen, "\n"), "\n")
	lines = lines[max(0, len(lines)-40):]
	for i, line := range lines {
		runes := []rune(line)
		lines[i] = "> " + string(runes[:min(len(runes), 512)])
	}
	return note + "Last pane lines (for context):\n" + strings.Join(lines, "\n"), nil
}

func (e *Engine) closeTranscriptID(ctx context.Context, p Peer) string {
	if p.Agent == "codex" {
		if id := os.Getenv("CODEX_THREAD_ID"); os.Getenv("TMUX_PANE") == p.Pane && closeSessionToken.MatchString(id) {
			return id
		}
		// An explicit resume names the conversation in the process argv.
		// Avoid guessing a fresh session ID from unrelated recent files.
		if p.PID > 0 {
			args, _ := e.Command(ctx, "ps", nil, "-o", "args=", "-p", strconv.Itoa(p.PID))
			words := strings.Fields(args)
			if len(words) >= 3 && words[1] == "resume" && closeSessionToken.MatchString(words[2]) {
				return words[2]
			}
		}
	}
	if p.Agent == "claude" && p.PID > 0 {
		configDir := os.Getenv("CLAUDE_CONFIG_DIR")
		if configDir == "" {
			home, _ := os.UserHomeDir()
			configDir = filepath.Join(home, ".claude")
		}
		file, err := os.Open(filepath.Join(configDir, "sessions", strconv.Itoa(p.PID)+".json"))
		if err == nil {
			defer file.Close()
			if info, err := file.Stat(); err == nil && info.Size() <= 4096 {
				var session struct {
					SessionID string `json:"sessionId"`
				}
				if json.NewDecoder(file).Decode(&session) == nil && closeSessionToken.MatchString(session.SessionID) {
					return session.SessionID
				}
			}
		}
	}
	return ""
}
