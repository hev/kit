package attention

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/hooks"
	"github.com/hev/kit/internal/platformops"
	"github.com/hev/kit/internal/workspace"
)

// Delivery states of a Slack post.
const (
	StatusQueued    = "queued"
	StatusDelivered = "delivered"
	StatusFailed    = "failed"
	// StatusUncertain is a post that reached Slack without kit learning the
	// answer: its process stopped mid-send, or the connection dropped after
	// the request was written. Slack may have posted it, so kit never posts
	// it again on its own (at most once); hev s and show name it.
	StatusUncertain = "uncertain"
)

// uncertainCrash explains a send interrupted by its process stopping.
const uncertainCrash = "a post was in flight when its process stopped; Slack may have it, so it is not reposted"

// MaxAttempts bounds retries: with backoff capped at an hour, about a day.
const MaxAttempts = 30

const maxBackoff = time.Hour

// Delivery is one notice's Slack post.
type Delivery struct {
	Status      string    `json:"status"`
	Channel     string    `json:"channel"`
	TS          string    `json:"ts,omitempty"`
	Attempts    int       `json:"attempts,omitempty"`
	Error       string    `json:"error,omitempty"`
	NextAttempt time.Time `json:"next_attempt,omitzero"`
	// Lease marks a post in progress so a concurrent flush does not repeat it.
	Lease time.Time `json:"lease,omitzero"`
	// Sending is set, durably, just before the request goes to Slack and
	// cleared with its answer. Found set under an expired lease, it means
	// the sender stopped mid-send: the outcome is unknown and the post
	// becomes uncertain rather than being repeated.
	Sending   time.Time `json:"sending,omitzero"`
	Delivered time.Time `json:"delivered,omitzero"`
	// Workspace and Route name a [workspaces.<ws>.slack.channels.<route>]
	// delivery; both are empty for [notify.slack].
	Workspace string `json:"workspace,omitempty"`
	Route     string `json:"route,omitempty"`
}

// Record is a notice's durable outbox entry, keyed by notice ID. Its
// existence is what makes a re-emitted notice a no-op.
type Record struct {
	Notice   Notice    `json:"notice"`
	StateDir string    `json:"state_dir,omitempty"`
	Created  time.Time `json:"created"`
	// Hooks is when handlers ran; they run at most once per notice.
	Hooks time.Time `json:"hooks,omitzero"`
	// Slack is nil when this host has no [notify.slack] or its kinds do not
	// include the notice's; SlackSkip then says which.
	Slack     *Delivery `json:"slack,omitempty"`
	SlackSkip string    `json:"slack_skip,omitempty"`
	// Routes are the deliveries after Slack when a workspace has more than
	// one notify channel taking the notice's kind.
	Routes []*Delivery `json:"routes,omitempty"`
}

// slots is how many deliveries the record has.
func (r *Record) slots() int {
	if r.Slack == nil {
		return 0
	}
	return 1 + len(r.Routes)
}

// slot is delivery i: 0 is Slack, then Routes.
func (r *Record) slot(i int) *Delivery {
	switch {
	case i == 0:
		return r.Slack
	case i > 0 && i-1 < len(r.Routes):
		return r.Routes[i-1]
	}
	return nil
}

// deliveries lists every delivery.
func (r *Record) deliveries() []*Delivery {
	var out []*Delivery
	for i := 0; i < r.slots(); i++ {
		if d := r.slot(i); d != nil {
			out = append(out, d)
		}
	}
	return out
}

// shown is the delivery a run's status names: the one most in need of
// attention.
func (r *Record) shown() *Delivery {
	rank := map[string]int{StatusDelivered: 1, StatusQueued: 2, StatusFailed: 3, StatusUncertain: 4}
	var best *Delivery
	for _, d := range r.deliveries() {
		if best == nil || rank[d.Status] > rank[best.Status] || (d.Status == best.Status && d.Attempts > best.Attempts) {
			best = d
		}
	}
	return best
}

// RootEnv overrides the outbox directory.
const RootEnv = "HEV_ATTENTION_DIR"

// Root is the outbox directory: HEV_ATTENTION_DIR or ~/.hev/attention.
func Root() string {
	if d := os.Getenv(RootEnv); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "hev-attention")
	}
	return filepath.Join(home, ".hev", "attention")
}

// Emitter emits notices on this host.
type Emitter struct {
	Root      string
	Config    Config
	ConfigErr error
	// Workspaces are this host's workspaces; one whose Slack table has notify
	// channels takes its notices instead of [notify.slack].
	Workspaces   map[string]workspace.Workspace
	WorkspaceErr error
	// Workspace is the workspace of a notice that names none.
	Workspace string
	Post      Poster
	Token     func(ctx context.Context, ref string) (string, error)
	// Hooks runs run-lifecycle handlers; nil uses hev-hook-NAME on PATH.
	Hooks func(ctx context.Context, event string, payload []byte)
	Now   func() time.Time
}

// Default is an emitter for this host's config.
func Default() *Emitter {
	if testing.Testing() && os.Getenv(RootEnv) == "" {
		// A test binary never reaches the operator's Slack or outbox unless
		// it set up its own outbox.
		return &Emitter{Root: filepath.Join(os.TempDir(), "hev-attention-test-"+fmt.Sprint(os.Getpid())), Hooks: func(context.Context, string, []byte) {}}
	}
	cfg, err := LoadConfig(ConfigPath())
	e := &Emitter{Root: Root(), Config: cfg, ConfigErr: err}
	e.loadWorkspaces(ConfigPath())
	return e
}

// loadWorkspaces reads the workspaces' Slack tables and the workspace this
// process runs in.
func (e *Emitter) loadWorkspaces(path string) {
	wc, err := workspace.Read(path)
	if err != nil {
		e.WorkspaceErr = err
		return
	}
	e.Workspaces = wc.Workspaces
	cwd, _ := os.Getwd()
	if sel, err := wc.Resolve("", cwd); err == nil {
		e.Workspace = sel.Name
	}
}

// target is where one delivery posts.
type target struct {
	Channel, Token, Tag string
}

// target resolves a delivery against the current config: nil when its
// channel is no longer configured to take notices (it is then not posted).
func (e *Emitter) target(d *Delivery) *target {
	if d.Route == "" {
		s := e.Config.Slack
		if s == nil {
			return nil
		}
		return &target{Channel: s.Channel, Token: s.Token, Tag: s.Tag}
	}
	w, ok := e.Workspaces[d.Workspace]
	if !ok || w.Slack == nil || w.Slack.Token == "" {
		return nil
	}
	c, ok := w.Slack.Channels[d.Route]
	if !ok || c.ID != d.Channel || !workspace.HasCapability(c.Capabilities, workspace.CapabilityNotify) {
		return nil
	}
	return &target{Channel: c.ID, Token: w.Slack.Token, Tag: c.Tag}
}

// routes picks a notice's deliveries. A workspace whose Slack table has
// notify channels owns its notices: they go to those of its channels whose
// kinds include the notice's, with its bot token, and never to a channel
// without notify. A workspace without notify channels (or none at all) uses
// [notify.slack].
func (e *Emitter) routes(n Notice) ([]*Delivery, string) {
	ws := n.Workspace
	if ws == "" {
		ws = e.Workspace
	}
	if w, ok := e.Workspaces[ws]; ok && w.Slack != nil {
		if roles := w.Slack.NotifyChannels(); len(roles) > 0 {
			var out []*Delivery
			for _, role := range roles {
				if c := w.Slack.Channels[role]; c.Wants(n.Event) {
					out = append(out, &Delivery{Status: StatusQueued, Channel: c.ID, Workspace: ws, Route: role})
				}
			}
			if len(out) == 0 {
				return nil, "kind not in workspace " + ws + " notify channels' kinds"
			}
			return out, ""
		}
	}
	switch s := e.Config.Slack; {
	case s == nil:
		return nil, "not configured"
	case !s.Wants(n.Event):
		return nil, "kind not in [notify.slack] kinds"
	}
	return []*Delivery{{Status: StatusQueued, Channel: e.Config.Slack.Channel}}, ""
}

// hasRoutes reports whether any workspace posts its own notices.
func (e *Emitter) hasRoutes() bool {
	for _, w := range e.Workspaces {
		if len(w.Slack.NotifyChannels()) > 0 {
			return true
		}
	}
	return false
}

func (e *Emitter) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *Emitter) poster() Poster {
	if e.Post != nil {
		return e.Post
	}
	return DefaultPoster()
}

func (e *Emitter) token(ctx context.Context, ref string) (string, error) {
	if e.Token != nil {
		return e.Token(ctx, ref)
	}
	return ResolveToken(ctx, ref)
}

func (e *Emitter) runHooks(ctx context.Context, n Notice) {
	b, err := json.Marshal(n)
	if err != nil {
		return
	}
	if e.Hooks != nil {
		e.Hooks(ctx, n.Event, b)
		return
	}
	cfg, _ := hooks.LoadConfig(ConfigPath())
	hooks.RunLifecycle(ctx, n.Event, b, os.Getenv("PATH"), cfg, hooks.DefaultLog())
}

func (e *Emitter) recordPath(id string) string {
	return filepath.Join(e.Root, "outbox", safeName(id)+".json")
}

func safeName(id string) string {
	ok := id != "" && len(id) <= 80
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			ok = false
		}
	}
	if ok {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "h_" + hex.EncodeToString(sum[:16])
}

func (e *Emitter) lock() (func(), error) {
	if err := os.MkdirAll(filepath.Join(e.Root, "outbox"), 0700); err != nil {
		return nil, err
	}
	return platformops.LockPath(filepath.Join(e.Root, "outbox.lock"), false)
}

// Emit records n, runs hook handlers once and posts it to Slack when this host
// is configured for its kind. A notice whose ID was already emitted (a retry,
// a restart, a redelivered pull) is not handled again; a still-queued post of
// it is retried if due. stateDir is the run or orchestrator directory the
// notice is about ("" for none): its Slack thread and delivery status are
// kept there. Emit never panics, and its error is for logging only.
func (e *Emitter) Emit(ctx context.Context, n Notice, stateDir string) error {
	return e.emit(ctx, n, stateDir, true)
}

// Queue is Emit without the post: it records the notice and runs hooks, and
// a later Flush posts it. Callers holding locks use it.
func (e *Emitter) Queue(ctx context.Context, n Notice, stateDir string) error {
	return e.emit(ctx, n, stateDir, false)
}

func (e *Emitter) emit(ctx context.Context, n Notice, stateDir string, post bool) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("attention: %v", p)
		}
	}()
	n = n.Clean()
	if e.Config.Client {
		n.Client = true
		n = n.Clean()
	}
	if n.ID == "" || !ValidKind(n.Event) {
		return fmt.Errorf("attention: notice needs an ID and a kind")
	}
	path := e.recordPath(n.ID)
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	if _, statErr := os.Stat(path); statErr == nil {
		unlock()
		if !post {
			return nil
		}
		return e.deliver(ctx, path)
	}
	// Every recorded notice says who it is for, and so does its hook event.
	n = n.attributed()
	rec := Record{Notice: n, StateDir: stateDir, Created: e.now(), Hooks: e.now()}
	if ds, skip := e.routes(n); len(ds) > 0 {
		rec.Slack, rec.Routes = ds[0], ds[1:]
		if len(rec.Routes) == 0 {
			rec.Routes = nil
		}
	} else {
		rec.SlackSkip = skip
	}
	err = writeJSON(path, rec)
	unlock()
	if err != nil {
		return err
	}
	e.runHooks(ctx, n)
	writeStatus(stateDir, rec)
	if !post {
		return nil
	}
	return e.deliver(ctx, path)
}

// Flush retries every queued post that is due. It returns how many it
// delivered.
func (e *Emitter) Flush(ctx context.Context) int {
	entries, err := os.ReadDir(filepath.Join(e.Root, "outbox"))
	if err != nil {
		return 0
	}
	delivered := 0
	for _, ent := range entries {
		if ent.IsDir() || filepath.Ext(ent.Name()) != ".json" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		path := filepath.Join(e.Root, "outbox", ent.Name())
		var r Record
		if readJSON(path, &r) != nil {
			continue
		}
		var queued []int
		for i := 0; i < r.slots(); i++ {
			if d := r.slot(i); d != nil && d.Status == StatusQueued {
				queued = append(queued, i)
			}
		}
		if len(queued) == 0 {
			continue
		}
		_ = e.deliver(ctx, path)
		var after Record
		if readJSON(path, &after) == nil {
			for _, i := range queued {
				if d := after.slot(i); d != nil && d.Status == StatusDelivered {
					delivered++
				}
			}
		}
	}
	return delivered
}

// deliver posts one queued record if it is due and unleased. It is at most
// once per notice ID: a post that may have reached Slack is never sent again,
// even across a crash and restart (see Delivery.Sending).
func (e *Emitter) deliver(ctx context.Context, path string) error {
	var rec Record
	if err := readJSON(path, &rec); err != nil {
		return err
	}
	var first error
	for i := 0; i < rec.slots(); i++ {
		if err := e.deliverSlot(ctx, path, i); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// deliverSlot posts delivery i of a record.
func (e *Emitter) deliverSlot(ctx context.Context, path string, slot int) error {
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	var rec Record
	if err = readJSON(path, &rec); err != nil {
		unlock()
		return err
	}
	now := e.now()
	d := rec.slot(slot)
	if d == nil || d.Status != StatusQueued || d.NextAttempt.After(now) || d.Lease.After(now) {
		unlock()
		return nil
	}
	if !d.Sending.IsZero() {
		// The lease ran out with a send started and no answer recorded;
		// Sending stays as the time it went out.
		d.Status, d.Error, d.Lease, d.NextAttempt = StatusUncertain, uncertainCrash, time.Time{}, time.Time{}
		err = writeJSON(path, rec)
		unlock()
		if err == nil {
			writeStatus(rec.StateDir, rec)
		}
		return err
	}
	s := e.target(d)
	if s == nil {
		// Configured when queued, not now: keep it for a host that has it.
		unlock()
		return nil
	}
	lease := now.Add(2 * time.Minute)
	d.Lease = lease
	err = writeJSON(path, rec)
	unlock()
	if err != nil {
		return err
	}

	// Everything that can fail before the request is a definite miss.
	tok, err := e.token(ctx, s.Token)
	if err != nil {
		return e.settle(path, slot, "", "", err)
	}

	// Commit to sending: from here a stopped process leaves an unknown
	// outcome on disk.
	if unlock, err = e.lock(); err != nil {
		return err
	}
	var cur Record
	if err = readJSON(path, &cur); err != nil || cur.slot(slot) == nil || !cur.slot(slot).Lease.Equal(lease) || cur.slot(slot).Status != StatusQueued {
		// Another sender took it over; leave it to them.
		unlock()
		return err
	}
	cur.slot(slot).Sending = e.now()
	err = writeJSON(path, cur)
	unlock()
	if err != nil {
		return err
	}

	channel, ts, postErr := e.post(ctx, s, d, rec, tok)
	return e.settle(path, slot, channel, ts, postErr)
}

// settle records a post's answer and releases its lease.
func (e *Emitter) settle(path string, slot int, channel, ts string, postErr error) error {
	unlock, err := e.lock()
	if err != nil {
		return err
	}
	defer unlock()
	var cur Record
	if err = readJSON(path, &cur); err != nil {
		return err
	}
	d := cur.slot(slot)
	if d == nil {
		return postErr
	}
	d.Lease, d.Sending = time.Time{}, time.Time{}
	var uncertain UncertainError
	switch {
	case postErr == nil:
		d.Status, d.Error, d.NextAttempt, d.TS, d.Delivered = StatusDelivered, "", time.Time{}, ts, e.now()
		if channel != "" {
			d.Channel = channel
		}
	case errors.As(postErr, &uncertain):
		d.Attempts++
		d.Status, d.NextAttempt = StatusUncertain, time.Time{}
		d.Error = OneLine("outcome unknown, not reposted: "+postErr.Error(), 200)
	default:
		d.Attempts++
		d.Error = OneLine(postErr.Error(), 200)
		if d.Attempts >= MaxAttempts {
			d.Status, d.NextAttempt = StatusFailed, time.Time{}
		} else {
			d.NextAttempt = e.now().Add(backoff(d.Attempts))
		}
	}
	if err = writeJSON(path, cur); err != nil {
		return err
	}
	writeStatus(cur.StateDir, cur)
	return postErr
}

func backoff(attempts int) time.Duration {
	d := time.Minute
	for i := 1; i < attempts && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, maxBackoff)
}

// thread is the Slack thread of one run or orchestrator, kept beside its
// state (slack-thread.json) or, for a notice without local state (one pulled
// from another host), under the outbox's threads/.
type thread struct {
	Key string `json:"key"`
	// Configured is the [notify.slack] channel the thread was started for;
	// Channel is the conversation Slack answered with (a DM's D... ID).
	Configured string `json:"configured_channel"`
	Channel    string `json:"channel"`
	TS         string `json:"ts"`
}

// ThreadFile is the thread record's name in a run or orchestrator directory.
const ThreadFile = "slack-thread.json"

// threadPath keeps one thread per destination: [notify.slack]'s in
// ThreadFile, each workspace channel's in slack-thread.WS.ROUTE.json.
func (e *Emitter) threadPath(rec Record, d *Delivery) string {
	if rec.StateDir != "" {
		if d.Route != "" && workspace.ValidName(d.Workspace) && workspace.ValidName(d.Route) {
			return filepath.Join(rec.StateDir, "slack-thread."+d.Workspace+"."+d.Route+".json")
		}
		return filepath.Join(rec.StateDir, ThreadFile)
	}
	key := rec.Notice.Thread
	if d.Route != "" {
		key += "\x00" + d.Workspace + "\x00" + d.Route
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(e.Root, "threads", hex.EncodeToString(sum[:16])+".json")
}

func (e *Emitter) post(ctx context.Context, s *target, d *Delivery, rec Record, tok string) (string, string, error) {
	text := rec.Notice.Message(s.Tag)
	tp := e.threadPath(rec, d)
	var th thread
	if readJSON(tp, &th) != nil || th.Configured != s.Channel || th.Key != rec.Notice.Thread {
		th = thread{}
	}
	p := e.poster()
	if th.TS != "" {
		ch, ts, err := p.Post(ctx, SlackMessage{Token: tok, Channel: th.Channel, Text: text, ThreadTS: th.TS})
		if err == nil || !threadGone(err) {
			return ch, ts, err
		}
	}
	ch, ts, err := p.Post(ctx, SlackMessage{Token: tok, Channel: s.Channel, Text: text})
	if err != nil {
		return "", "", err
	}
	th = thread{Key: rec.Notice.Thread, Configured: s.Channel, Channel: ch, TS: ts}
	if th.Channel == "" {
		th.Channel = s.Channel
	}
	if mkErr := os.MkdirAll(filepath.Dir(tp), 0700); mkErr == nil {
		_ = writeJSON(tp, th)
	}
	return ch, ts, nil
}

// StatusFile keeps the latest deliveries of one run or orchestrator, for
// dispatch show, orchestrate show and ls.
const StatusFile = "attention.json"

// Entry is one notice's delivery as shown.
type Entry struct {
	ID          string    `json:"id"`
	Event       string    `json:"event"`
	Source      string    `json:"source"`
	Time        time.Time `json:"time"`
	Message     string    `json:"message"`
	Slack       string    `json:"slack,omitempty"`
	Attempts    int       `json:"attempts,omitempty"`
	Error       string    `json:"error,omitempty"`
	NextAttempt time.Time `json:"next_attempt,omitzero"`
}

const statusKeep = 20

func writeStatus(dir string, rec Record) {
	if dir == "" {
		return
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return
	}
	p := filepath.Join(dir, StatusFile)
	var list []Entry
	_ = readJSON(p, &list)
	ent := Entry{ID: rec.Notice.ID, Event: rec.Notice.Event, Source: rec.Notice.Source, Time: rec.Created, Message: strings.SplitN(rec.Notice.Message(""), "\n", 2)[0], Slack: rec.SlackSkip}
	if d := rec.shown(); d != nil {
		ent.Slack, ent.Attempts, ent.Error, ent.NextAttempt = d.Status, d.Attempts, d.Error, d.NextAttempt
	}
	replaced := false
	for i := range list {
		if list[i].ID == ent.ID {
			list[i], replaced = ent, true
		}
	}
	if !replaced {
		list = append(list, ent)
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Time.Before(list[j].Time) })
	if len(list) > statusKeep {
		list = list[len(list)-statusKeep:]
	}
	_ = writeJSON(p, list)
}

// ReadStatus returns the deliveries recorded in a run or orchestrator
// directory, oldest first.
func ReadStatus(dir string) []Entry {
	var list []Entry
	_ = readJSON(filepath.Join(dir, StatusFile), &list)
	return list
}

// StatusLine summarizes undelivered Slack posts for one directory: "" when
// every post went through (or none was due).
func StatusLine(dir string) string {
	var queued, failed, uncertain int
	var last, unsure Entry
	for _, e := range ReadStatus(dir) {
		switch e.Slack {
		case StatusUncertain:
			uncertain++
			unsure = e
		case StatusQueued:
			if e.Attempts > 0 {
				queued++
				last = e
			}
		case StatusFailed:
			failed++
			last = e
		}
	}
	switch {
	case uncertain > 0:
		return "slack notice uncertain (check Slack; not reposted): " + unsure.Error
	case failed > 0:
		return fmt.Sprintf("slack notice failed after %d attempts: %s", last.Attempts, last.Error)
	case queued > 0:
		return fmt.Sprintf("slack notice retrying (attempt %d, next %s): %s", last.Attempts, last.NextAttempt.Local().Format("15:04"), last.Error)
	}
	return ""
}

// Summary counts this host's outbox, for hev s.
type Summary struct {
	Delivered, Queued, Retrying, Failed, Uncertain int
	LastError                                      string
}

// Summarize reads the outbox.
func (e *Emitter) Summarize() Summary {
	var s Summary
	entries, _ := os.ReadDir(filepath.Join(e.Root, "outbox"))
	var lastTime time.Time
	for _, ent := range entries {
		var r Record
		if readJSON(filepath.Join(e.Root, "outbox", ent.Name()), &r) != nil || r.Slack == nil {
			continue
		}
		for _, d := range r.deliveries() {
			switch d.Status {
			case StatusDelivered:
				s.Delivered++
			case StatusFailed:
				s.Failed++
			case StatusUncertain:
				s.Uncertain++
			case StatusQueued:
				if d.Attempts > 0 {
					s.Retrying++
				} else {
					s.Queued++
				}
			}
			if d.Error != "" && r.Created.After(lastTime) {
				lastTime, s.LastError = r.Created, d.Error
			}
		}
	}
	return s
}

// Describe is the one-line transport status for hev s.
func (e *Emitter) Describe() string {
	line := e.describe()
	if e.WorkspaceErr != nil {
		line += "; workspace slack: " + OneLine(e.WorkspaceErr.Error(), 120)
	}
	return line
}

func (e *Emitter) describe() string {
	if e.ConfigErr != nil {
		return "notify: " + OneLine(e.ConfigErr.Error(), 200)
	}
	s := e.Config.Slack
	routes := e.describeRoutes()
	if s == nil && routes == "" {
		return "notify: no [notify.slack] on this host; notices reach owners through peers (or notices pull)"
	}
	sum := e.Summarize()
	var dest []string
	if s != nil {
		dest = append(dest, fmt.Sprintf("%s (%s)", s.Channel, strings.Join(s.Kinds, ",")))
	}
	if routes != "" {
		dest = append(dest, routes)
	}
	line := fmt.Sprintf("notify: slack to %s: %d delivered", strings.Join(dest, "; "), sum.Delivered)
	if sum.Queued > 0 {
		line += fmt.Sprintf(", %d queued", sum.Queued)
	}
	if sum.Retrying > 0 {
		line += fmt.Sprintf(", %d retrying", sum.Retrying)
	}
	if sum.Failed > 0 {
		line += fmt.Sprintf(", %d failed", sum.Failed)
	}
	if sum.Uncertain > 0 {
		line += fmt.Sprintf(", %d uncertain (check Slack; not reposted)", sum.Uncertain)
	}
	if sum.LastError != "" && sum.Retrying+sum.Failed+sum.Uncertain > 0 {
		line += "; last error: " + sum.LastError
	}
	return line
}

// describeRoutes names each workspace's notify channels: "workspace hev
// ops (needs-you,ready)".
func (e *Emitter) describeRoutes() string {
	var names []string
	for name, w := range e.Workspaces {
		if len(w.Slack.NotifyChannels()) > 0 {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var parts []string
	for _, name := range names {
		s := e.Workspaces[name].Slack
		var chans []string
		for _, role := range s.NotifyChannels() {
			chans = append(chans, role+" ("+strings.Join(s.Channels[role].ChannelKinds(), ",")+")")
		}
		parts = append(parts, "workspace "+name+" "+strings.Join(chans, ", "))
	}
	return strings.Join(parts, "; ")
}

func readJSON(p string, v any) error {
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSON(p string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Emit emits n through this host's default emitter, bounded by a short
// deadline so a slow Slack or secret read never holds a run or round.
func Emit(n Notice, stateDir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	return Default().Emit(ctx, n, stateDir)
}

// Queue records n through this host's default emitter for a later Flush.
func Queue(n Notice, stateDir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return Default().Queue(ctx, n, stateDir)
}

// Flush retries this host's due posts under a deadline.
func Flush(ctx context.Context) int {
	e := Default()
	if e.Config.Slack == nil && !e.hasRoutes() {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	return e.Flush(ctx)
}
