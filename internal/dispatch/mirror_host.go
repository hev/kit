package dispatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/internal/hostlabel"
	"github.com/hev/kit/internal/redact"
	"github.com/hev/kit/pkg/kitapi"
)

// Host-side order mirroring. hevd on an execution host whose own workspace
// configuration has a [kit] binding publishes that host's runs and
// orchestrators to PUT /v1/orders/mirror. Nothing here ever receives a key
// from another machine: the key is read from this host's config, per run
// workspace, and a workspace without a binding is never published.
//
// Durable state lives under Root()/.mirror:
//
//	dirty/NAME   an empty marker: NAME changed and is not yet acknowledged.
//	             Mutations, journal appends and round completions write it;
//	             a failed publish leaves it, so restarts replay it.
//	state/NAME.json  the last acknowledged snapshot fingerprint, the hashes
//	             of acknowledged updates and the file stamp seen, so a sweep
//	             skips clean terminal records with a few stat calls.
//	heartbeat.json   when the loop last ran and which workspaces it mirrors.
const (
	mirrorStateRoot = ".mirror"
	// hostMirrorInterval is one pass; hostMirrorFullSweep re-stats every
	// record; hostMirrorVerify compares the hosted list with local state.
	hostMirrorInterval  = 15 * time.Second
	hostMirrorFullSweep = 10 * time.Minute
	hostMirrorVerify    = 30 * time.Minute
	// hostMirrorReassert re-sends an active order's snapshot even when
	// unchanged, restoring a row the service no longer has.
	hostMirrorReassert = 10 * time.Minute
	// hostMirrorRecent is how far back a sweep picks up records it never
	// published; older ones need `hev dispatch reindex --all`.
	hostMirrorRecent = 7 * 24 * time.Hour
	// Bounds per pass.
	hostMirrorPerPass     = 32
	hostMirrorConcurrency = 4
	hostMirrorBatches     = 8
	hostMirrorMaxAcked    = 8192
	hostMirrorMaxDirty    = 256
	heartbeatFresh        = 2 * time.Minute
)

func mirrorRoot() string          { return filepath.Join(Root(), mirrorStateRoot) }
func mirrorDirtyDir() string      { return filepath.Join(mirrorRoot(), "dirty") }
func mirrorStateDir() string      { return filepath.Join(mirrorRoot(), "state") }
func mirrorHeartbeatPath() string { return filepath.Join(mirrorRoot(), "heartbeat.json") }

// MarkMirrorDirty records that NAME (a run, or o-NAME for an orchestrator)
// changed. It is cheap and never fails the caller.
func MarkMirrorDirty(name string) {
	if !ValidAddress(name) {
		return
	}
	if os.MkdirAll(mirrorDirtyDir(), 0700) != nil {
		return
	}
	path := filepath.Join(mirrorDirtyDir(), name)
	now := time.Now()
	if os.Chtimes(path, now, now) == nil {
		return
	}
	if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600); err == nil {
		_ = f.Close()
	}
}

type mirrorHeartbeat struct {
	At         time.Time `json:"at"`
	Workspaces []string  `json:"workspaces"`
}

// HostMirrors reports whether this host's hevd is mirroring workspace's
// orders itself: the workspace has a binding here and the loop ran recently.
func HostMirrors(ws string) bool {
	var hb mirrorHeartbeat
	if readJSON(mirrorHeartbeatPath(), &hb) != nil || time.Since(hb.At) > heartbeatFresh {
		return false
	}
	ws = workspaceOfRun(ws)
	for _, w := range hb.Workspaces {
		if w == ws {
			_, ok := orderMirrorSignIn(ws)
			return ok
		}
	}
	return false
}

type mirrorState struct {
	Fingerprint string    `json:"fingerprint,omitempty"`
	Acked       []string  `json:"acked,omitempty"`
	Stamp       string    `json:"stamp,omitempty"`
	Host        string    `json:"host,omitempty"`
	Workspace   string    `json:"workspace,omitempty"`
	Started     time.Time `json:"started,omitzero"`
	Sent        time.Time `json:"sent,omitzero"`
	Active      bool      `json:"active,omitempty"`
	Failures    int       `json:"failures,omitempty"`
	NextTry     time.Time `json:"next_try,omitzero"`
	// Pruned is when hev dispatch prune removed the run directory; the
	// state stays as a tombstone so verify never re-queues it.
	Pruned time.Time `json:"pruned,omitzero"`
}

func loadMirrorState(name string) (mirrorState, bool) {
	var st mirrorState
	err := readJSON(filepath.Join(mirrorStateDir(), name+".json"), &st)
	return st, err == nil
}

func saveMirrorState(name string, st mirrorState) error {
	if len(st.Acked) > hostMirrorMaxAcked {
		st.Acked = st.Acked[len(st.Acked)-hostMirrorMaxAcked:]
	}
	if err := os.MkdirAll(mirrorStateDir(), 0700); err != nil {
		return err
	}
	return WriteJSON(filepath.Join(mirrorStateDir(), name+".json"), st)
}

// mirrorStamp is a cheap change detector: size and mtime of the files a
// snapshot reads.
func mirrorStamp(name string) string {
	var dir string
	var files []string
	if orch, ok := strings.CutPrefix(name, "o-"); ok {
		dir = OrchestratorDir(orch)
		files = []string{"state.json", "stop", JournalFile, "rounds", "steer", "attention.json"}
	} else {
		dir = filepath.Join(Root(), name)
		files = []string{"meta.json", "result.json", "status.md", "report.md", JournalFile, "decisions.json", "steer", "stop"}
	}
	var b strings.Builder
	for _, f := range files {
		if info, err := os.Stat(filepath.Join(dir, f)); err == nil {
			fmt.Fprintf(&b, "%s:%d:%d;", f, info.Size(), info.ModTime().UnixNano())
		}
	}
	return b.String()
}

// orchestratorWireState maps orchestrator states onto the hosted RunState
// vocabulary, which the service validates.
func orchestratorWireState(state string) string {
	switch state {
	case "complete", "handed-off":
		return "done"
	case "stopped":
		return "halted"
	case "broken":
		return "failed"
	}
	return "running"
}

// readOrchestratorMirror is an orchestrator's metadata-only snapshot, named
// o-NAME like its ls row.
func readOrchestratorMirror(name string) (*kitapi.MirroredOrder, string) {
	spec, err := LoadOrchestrator(name)
	if err != nil {
		return nil, ""
	}
	states, err := ListOrchestrators()
	if err != nil {
		return nil, ""
	}
	for _, st := range states {
		if st.Name != name {
			continue
		}
		host := st.Host
		if host == "" {
			host = spec.Host
		}
		if host == "" {
			// A local orchestrator is listed under this host's own label.
			host = strings.ToLower(hostlabel.Self(os.Hostname))
		}
		m := Meta{Order: Order{Name: "o-" + name, Host: host, Harness: spec.Harness}, Start: st.Start}
		state := orchestratorWireState(st.State)
		var result Result
		stamp := st.Start
		if info, err := os.Stat(filepath.Join(OrchestratorDir(name), "state.json")); err == nil && info.ModTime().After(stamp) {
			stamp = info.ModTime().UTC()
		}
		if !mirrorActive(state) {
			result.End = stamp
		}
		result.Error = st.Error
		title := "orchestrator: " + firstGoalLine(spec.Goal)
		return mirrorOrder(m, result, state, title, stamp), workspaceOfRun(spec.WorkspaceName)
	}
	return nil, ""
}

func firstGoalLine(goal string) string {
	for _, line := range strings.Split(goal, "\n") {
		if line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#")); line != "" {
			line, _ = clip(line, 400)
			return line
		}
	}
	return ""
}

// hostSnapshot reads NAME's snapshot and workspace on this host; nil means
// there is nothing this host should publish for it.
func hostSnapshot(name string) (*kitapi.MirroredOrder, string) {
	if orch, ok := strings.CutPrefix(name, "o-"); ok {
		order, ws := readOrchestratorMirror(orch)
		if order != nil {
			order.Updates = orchestratorUpdates(orch)
		}
		return order, ws
	}
	var m Meta
	if readJSON(filepath.Join(Root(), name, "meta.json"), &m) != nil {
		var entry queueEntry
		if readJSON(queuePath(name), &entry) == nil {
			ws := workspaceOfRun(entry.Request.Meta.WorkspaceName)
			order, _ := readOrderMirror(name, ws)
			return order, ws
		}
		return nil, ""
	}
	if m.Imported || m.Forward != nil {
		return nil, ""
	}
	ws := workspaceOfRun(m.WorkspaceName)
	order, _ := readOrderMirror(name, ws)
	if order != nil {
		order.Updates = mirrorUpdates(Root(), m)
	}
	return order, ws
}

var (
	wireLabel  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)
	wireSource = regexp.MustCompile(`^[a-zA-Z0-9:._-]{1,128}$`)
	wireHead   = regexp.MustCompile(`^[a-f0-9]{7,64}$`)
)

// validWireUpdate keeps only updates the hosted service accepts, so one
// malformed record cannot wedge a whole order's batches.
func validWireUpdate(u kitapi.OrderUpdate, now time.Time) bool {
	return wireSource.MatchString(u.Source) && wireLabel.MatchString(u.Outcome) && u.At.Year() >= 2000 &&
		!u.At.After(now.Add(4*time.Minute)) && len(u.Text) <= 4096 && len(u.Actor) <= 120 &&
		(u.Head == "" || wireHead.MatchString(u.Head))
}

func updateKey(u kitapi.OrderUpdate) string {
	b, _ := json.Marshal(u)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:12])
}

func orderFingerprint(o kitapi.MirroredOrder) string {
	o.Updates = nil
	if o.State == "died" {
		// A died snapshot stamps its end at read time.
		o.EndedAt, o.UpdatedAt = time.Time{}, time.Time{}
	}
	b, _ := json.Marshal(o)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// safeMirror applies the publisher's final redaction with this host's key.
func safeMirror(order kitapi.MirroredOrder, key string, now time.Time) (kitapi.MirroredOrder, bool) {
	scrubber, err := redact.New([]byte("hev dispatch mirrored order metadata"))
	if err != nil {
		return order, false
	}
	safe := order
	for _, field := range []*string{&safe.Title, &safe.Decision, &safe.Error} {
		*field, _ = clip(cleanMirrorText(scrubber, *field, key), 512)
	}
	safe.Updates = nil
	for _, u := range order.Updates {
		u.Text, _ = clip(cleanMirrorText(scrubber, u.Text, key), 4096)
		u.Actor, _ = clip(cleanMirrorText(scrubber, u.Actor, key), 120)
		if validWireUpdate(u, now) {
			safe.Updates = append(safe.Updates, u)
		}
	}
	return safe, true
}

// hostMirrorPublish sends one batch. Tests replace it.
var hostMirrorPublish = func(ctx context.Context, signIn mirrorSignIn, order kitapi.MirroredOrder) error {
	return kitapi.New(signIn.API, signIn.Key).MirrorOrder(ctx, order)
}

// hostMirrorHosted lists the names the hosted service has for one host
// label. Tests replace it.
var hostMirrorHosted = func(ctx context.Context, signIn mirrorSignIn, host string) (map[string]bool, error) {
	client := kitapi.New(signIn.API, signIn.Key)
	client.Retries = 0
	h := &HostedOrders{client: client, key: signIn.Key}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	orders, err := h.list(ctx, host)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, o := range orders {
		out[o.Name] = true
	}
	return out, nil
}

// HostMirror is the hevd loop's state. Its zero value is ready.
type HostMirror struct {
	mu        sync.Mutex
	active    map[string]bool
	lastFull  time.Time
	lastCheck time.Time
	now       func() time.Time
	// Published counts acknowledged batches, for tests and status.
	Published int
}

func (hm *HostMirror) clock() time.Time {
	if hm.now != nil {
		return hm.now()
	}
	return time.Now()
}

// RunHostMirror publishes this host's orders until ctx ends. It does nothing
// on a host without any [kit] binding.
func RunHostMirror(ctx context.Context) {
	hm := &HostMirror{}
	ticker := time.NewTicker(hostMirrorInterval)
	defer ticker.Stop()
	for {
		passCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		_ = hm.Pass(passCtx)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Pass runs one bounded publish pass and returns the first publish error.
func (hm *HostMirror) Pass(ctx context.Context) error {
	signIns := loadMirrorSignIns()
	if len(signIns) == 0 {
		return nil
	}
	now := hm.clock()
	var names []string
	for ws := range signIns {
		names = append(names, ws)
	}
	sort.Strings(names)
	if os.MkdirAll(mirrorRoot(), 0700) == nil {
		_ = WriteJSON(mirrorHeartbeatPath(), mirrorHeartbeat{At: now.UTC(), Workspaces: names})
	}
	hm.mu.Lock()
	if hm.active == nil {
		hm.active = map[string]bool{}
	}
	full := now.Sub(hm.lastFull) >= hostMirrorFullSweep
	verify := now.Sub(hm.lastCheck) >= hostMirrorVerify
	active := make([]string, 0, len(hm.active))
	for n := range hm.active {
		active = append(active, n)
	}
	hm.mu.Unlock()
	if verify {
		hm.verify(ctx, signIns, now)
		hm.mu.Lock()
		hm.lastCheck = now
		hm.mu.Unlock()
	}

	seen := map[string]bool{}
	var queue []string
	push := func(n string) {
		if !seen[n] && ValidAddress(n) {
			seen[n] = true
			queue = append(queue, n)
		}
	}
	if entries, err := os.ReadDir(mirrorDirtyDir()); err == nil {
		for i, e := range entries {
			if i >= hostMirrorMaxDirty {
				break
			}
			push(e.Name())
		}
	}
	sort.Strings(active)
	for _, n := range active {
		push(n)
	}
	if full {
		for _, n := range hm.sweep(now) {
			push(n)
		}
		hm.mu.Lock()
		hm.lastFull = now
		hm.mu.Unlock()
	}
	if len(queue) > hostMirrorPerPass {
		queue = queue[:hostMirrorPerPass]
	}
	var firstErr error
	var errMu sync.Mutex
	failures := 0
	sem := make(chan struct{}, hostMirrorConcurrency)
	var wg sync.WaitGroup
	for _, name := range queue {
		errMu.Lock()
		stop := failures >= 3 || ctx.Err() != nil
		errMu.Unlock()
		if stop {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(name string) {
			defer func() { <-sem; wg.Done() }()
			if err := hm.publish(ctx, name, signIns, now); err != nil {
				errMu.Lock()
				failures++
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
			}
		}(name)
	}
	wg.Wait()
	return firstErr
}

// sweep stats every record and returns the ones whose files changed since
// their last acknowledged publish, plus recent ones never published.
func (hm *HostMirror) sweep(now time.Time) []string {
	var out []string
	entries, err := os.ReadDir(Root())
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if orch, ok := strings.CutPrefix(name, "orch-"); ok {
			name = "o-" + orch
			if !ValidName(orch) {
				continue
			}
		} else if !ValidName(name) {
			continue
		}
		st, ok := loadMirrorState(name)
		switch {
		case ok && st.Stamp != mirrorStamp(name):
			out = append(out, name)
		case !ok:
			info, err := e.Info()
			if err == nil && now.Sub(info.ModTime()) < hostMirrorRecent {
				out = append(out, name)
			}
		}
	}
	return out
}

// verify restores rows the hosted service lost: a recently published record
// missing from the hosted list for its host has its acknowledgements
// cleared and is marked dirty.
func (hm *HostMirror) verify(ctx context.Context, signIns map[string]mirrorSignIn, now time.Time) {
	entries, err := os.ReadDir(mirrorStateDir())
	if err != nil {
		return
	}
	type scope struct{ ws, host string }
	byHost := map[scope][]string{}
	checked := 0
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !ValidAddress(name) || checked >= 512 {
			continue
		}
		st, ok := loadMirrorState(name)
		if !ok || st.Fingerprint == "" || st.Host == "" || !st.Pruned.IsZero() || now.Sub(st.Sent) > hostMirrorRecent && !st.Active {
			continue
		}
		checked++
		k := scope{workspaceOfRun(st.Workspace), st.Host}
		byHost[k] = append(byHost[k], name)
	}
	for k, names := range byHost {
		if ctx.Err() != nil {
			return
		}
		signIn, ok := signIns[k.ws]
		if !ok {
			continue
		}
		hosted, err := hostMirrorHosted(ctx, signIn, k.host)
		if err != nil {
			continue
		}
		for _, name := range names {
			if hosted[name] {
				continue
			}
			if st, ok := loadMirrorState(name); ok {
				st.Fingerprint, st.Acked = "", nil
				_ = saveMirrorState(name, st)
			}
			MarkMirrorDirty(name)
		}
	}
}

var errMirrorBackoff = errors.New("order mirror backing off")

// publish sends NAME's unacknowledged snapshot and updates in bounded
// batches, recording each acknowledged batch before the next.
func (hm *HostMirror) publish(ctx context.Context, name string, signIns map[string]mirrorSignIn, now time.Time) error {
	marker := filepath.Join(mirrorDirtyDir(), name)
	markerInfo, markerErr := os.Stat(marker)
	clearMarker := func() {
		if markerErr != nil {
			return
		}
		// A marker touched while this publish ran stays for the next pass.
		if info, err := os.Stat(marker); err == nil && !info.ModTime().After(markerInfo.ModTime()) {
			_ = os.Remove(marker)
		}
	}
	setActive := func(on bool) {
		hm.mu.Lock()
		if on {
			hm.active[name] = true
		} else {
			delete(hm.active, name)
		}
		hm.mu.Unlock()
	}
	stamp := mirrorStamp(name)
	order, ws := hostSnapshot(name)
	if order == nil {
		clearMarker()
		setActive(false)
		return nil
	}
	signIn, ok := signIns[ws]
	if !ok {
		// This host has no binding for the order's workspace: never
		// publish it, whatever another machine holds.
		clearMarker()
		setActive(false)
		return nil
	}
	st, _ := loadMirrorState(name)
	if !st.NextTry.IsZero() && now.Before(st.NextTry) {
		return errMirrorBackoff
	}
	safe, ok := safeMirror(*order, signIn.Key, now)
	if !ok {
		return fmt.Errorf("order mirror redaction unavailable")
	}
	acked := make(map[string]bool, len(st.Acked))
	for _, k := range st.Acked {
		acked[k] = true
	}
	var remaining []kitapi.OrderUpdate
	for _, u := range safe.Updates {
		if !acked[updateKey(u)] {
			remaining = append(remaining, u)
		}
	}
	fp := orderFingerprint(safe)
	isActive := mirrorActive(safe.State)
	reassert := isActive && now.Sub(st.Sent) >= hostMirrorReassert
	if fp == st.Fingerprint && len(remaining) == 0 && !reassert {
		st.Stamp, st.Active = stamp, isActive
		_ = saveMirrorState(name, st)
		clearMarker()
		setActive(isActive)
		return nil
	}
	batch := safe
	for i := 0; ; i++ {
		if i >= hostMirrorBatches {
			// The rest goes on the next pass.
			MarkMirrorDirty(name)
			_ = saveMirrorState(name, st)
			setActive(true)
			return nil
		}
		n := min(32, len(remaining))
		batch.Updates = remaining[:n]
		callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := hostMirrorPublish(callCtx, signIn, batch)
		cancel()
		if err != nil {
			st.Failures++
			if st.Failures >= 5 {
				st.NextTry = now.Add(time.Duration(min(st.Failures, 12)) * 5 * time.Minute)
			}
			_ = saveMirrorState(name, st)
			MarkMirrorDirty(name)
			mirrorDebug()
			return err
		}
		hm.mu.Lock()
		hm.Published++
		hm.mu.Unlock()
		for _, u := range batch.Updates {
			st.Acked = append(st.Acked, updateKey(u))
		}
		remaining = remaining[n:]
		if len(remaining) == 0 {
			break
		}
	}
	st.Fingerprint, st.Stamp, st.Host, st.Workspace, st.Started, st.Sent, st.Active = fp, stamp, safe.Host, ws, safe.StartedAt, now.UTC(), isActive
	st.Failures, st.NextTry = 0, time.Time{}
	if err := saveMirrorState(name, st); err != nil {
		return err
	}
	clearMarker()
	setActive(isActive)
	return nil
}

// MirrorBackfill marks every record of workspace on this host for host-side
// publishing, oldest first, bounded. It refuses on a host without its own
// binding for the workspace.
func MirrorBackfill(ws string) (int, error) {
	ws = workspaceOfRun(ws)
	if _, ok := orderMirrorSignIn(ws); !ok {
		return 0, fmt.Errorf("this host has no [kit] binding for workspace %s; it does not mirror orders", ws)
	}
	entries, err := os.ReadDir(Root())
	if err != nil {
		return 0, err
	}
	count := 0
	for _, e := range entries {
		if !e.IsDir() || count >= 10000 {
			continue
		}
		name := e.Name()
		if orch, ok := strings.CutPrefix(name, "orch-"); ok {
			spec, err := LoadOrchestrator(orch)
			if err != nil || workspaceOfRun(spec.WorkspaceName) != ws {
				continue
			}
			name = "o-" + orch
		} else {
			var m Meta
			if !ValidName(name) || readJSON(filepath.Join(Root(), name, "meta.json"), &m) != nil ||
				m.Forward != nil || m.Imported || workspaceOfRun(m.WorkspaceName) != ws {
				continue
			}
		}
		MarkMirrorDirty(name)
		count++
	}
	return count, nil
}
