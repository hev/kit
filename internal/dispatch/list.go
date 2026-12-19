package dispatch

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/internal/attention"
	"github.com/hev/kit/internal/hostlabel"
)

// ListFilter narrows a list on the target, before it reads a run's
// secondary files or serializes its row. Older targets ignore it and return
// every row, so callers still apply their own filters. Names and sandbox
// detail always cover the whole host.
type ListFilter struct {
	// OpenOnly drops closed runs and finished orchestrators.
	OpenOnly bool `json:"open_only,omitempty"`
	// Visible keeps only rows `hev dispatch ls` shows without --all.
	Visible bool     `json:"visible,omitempty"`
	States  []string `json:"states,omitempty"`
	Reply   string   `json:"reply,omitempty"`
	Tag     string   `json:"tag,omitempty"`
	Repo    string   `json:"repo,omitempty"`
	Names   []string `json:"names,omitempty"`
}

const maxListFilterValues = 64

func (f *ListFilter) valid() error {
	if f == nil {
		return nil
	}
	if len(f.States) > maxListFilterValues || len(f.Names) > maxListFilterValues {
		return fmt.Errorf("too many list filter values")
	}
	for _, v := range append(append([]string{f.Reply, f.Tag, f.Repo}, f.States...), f.Names...) {
		if len(v) > 512 || strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("invalid list filter")
		}
	}
	return nil
}

// replyMatches is followthrough.MatchesReply: an exact address, or a bare
// session matching the address's session.
func replyMatches(rowReply, want string) bool {
	if hostlabel.SameAddress(rowReply, want) {
		return true
	}
	if rowReply == "" || strings.Contains(rowReply, "/") {
		return false
	}
	_, session, ok := strings.Cut(want, "/")
	return ok && session == rowReply
}

// metaOK applies the filters that need only meta.json.
func (f *ListFilter) metaOK(m Meta) bool {
	if f == nil {
		return true
	}
	if f.Reply != "" && !replyMatches(m.Reply, f.Reply) {
		return false
	}
	if f.Tag != "" && m.Tag != f.Tag {
		return false
	}
	if f.Repo != "" && m.Repo != f.Repo {
		return false
	}
	if len(f.Names) > 0 {
		for _, n := range f.Names {
			if n == m.Name {
				return true
			}
		}
		return false
	}
	return true
}

// rowOK applies the filters that need the run's state.
func (f *ListFilter) rowOK(row Row) bool {
	if f == nil {
		return true
	}
	if f.OpenOnly {
		if row.State == StateClosed || row.Kind == "orch" && (row.State == "complete" || row.State == "stopped" || row.State == "handed-off") {
			return false
		}
	}
	if f.Visible && !VisibleByDefault(row) {
		return false
	}
	if len(f.States) > 0 {
		for _, s := range f.States {
			if s == row.State {
				return true
			}
		}
		return false
	}
	return true
}

func (f *ListFilter) keep(row Row) bool { return f.metaOK(row.Meta) && f.rowOK(row) }

// listRow strips what list rows never need: the embedded order asks (full
// order text) and the context bundle sources. show keeps them.
func listRow(row Row) Row {
	row.Asks = nil
	if row.ContextBundle != nil {
		cb := *row.ContextBundle
		cb.Sources = nil
		row.ContextBundle = &cb
	}
	return row
}

// The terminal row cache keeps the rows of ended runs, keyed by name and
// the size and mtime of every file the row is built from. Any write to
// those files changes the key; mutations also drop the entry at once.
var listCacheMax = 8192

// listDetailHook observes each run whose secondary files a list reads.
// Tests set it.
var listDetailHook func(name string)

type listCacheEntry struct {
	Key string `json:"key"`
	Row Row    `json:"row"`
}

var listCache = struct {
	sync.Mutex
	rows   map[string]listCacheEntry
	loaded bool
	dirty  bool
}{rows: map[string]listCacheEntry{}}

func listCachePath() string { return filepath.Join(Root(), mirrorStateRoot, "list-cache.json") }

// listCacheKey stats the row's inputs; "" means the row is not cacheable.
func listCacheKey(dir string) string {
	var b strings.Builder
	for _, f := range []string{"meta.json", "result.json", "schedule.json", attention.StatusFile, recoveryFile, "steer", "stop", "supervisor.json", "admission.json"} {
		info, err := os.Stat(filepath.Join(dir, f))
		switch {
		case err == nil:
			fmt.Fprintf(&b, "%d:%d;", info.Size(), info.ModTime().UnixNano())
		case os.IsNotExist(err):
			b.WriteString("-;")
		default:
			return ""
		}
	}
	return b.String()
}

func loadListCache() {
	if listCache.loaded {
		return
	}
	listCache.loaded = true
	b, err := os.ReadFile(listCachePath())
	if err != nil || len(b) > 64<<20 {
		return
	}
	var rows map[string]listCacheEntry
	if json.Unmarshal(b, &rows) == nil && len(rows) <= listCacheMax {
		listCache.rows = rows
	}
}

func cachedListRow(name, key string) (Row, bool) {
	if key == "" {
		return Row{}, false
	}
	listCache.Lock()
	defer listCache.Unlock()
	loadListCache()
	e, ok := listCache.rows[name]
	if !ok || e.Key != key {
		return Row{}, false
	}
	return e.Row, true
}

func storeListRow(name, key string, row Row) {
	if key == "" {
		return
	}
	listCache.Lock()
	defer listCache.Unlock()
	loadListCache()
	if _, ok := listCache.rows[name]; !ok && len(listCache.rows) >= listCacheMax {
		// Bounded: drop an arbitrary half rather than grow.
		n := 0
		for k := range listCache.rows {
			delete(listCache.rows, k)
			if n++; n >= listCacheMax/2 {
				break
			}
		}
	}
	listCache.rows[name] = listCacheEntry{Key: key, Row: row}
	listCache.dirty = true
}

// InvalidateListRow drops NAME's cached row.
func InvalidateListRow(name string) {
	listCache.Lock()
	defer listCache.Unlock()
	if _, ok := listCache.rows[name]; ok {
		delete(listCache.rows, name)
		listCache.dirty = true
	}
}

func saveListCache() {
	listCache.Lock()
	defer listCache.Unlock()
	if !listCache.dirty {
		return
	}
	listCache.dirty = false
	if os.MkdirAll(filepath.Dir(listCachePath()), 0700) != nil {
		return
	}
	_ = WriteJSON(listCachePath(), listCache.rows)
}

// noteRunChanged is called after every mutation of NAME on this host.
func noteRunChanged(name string) {
	if !ValidAddress(name) {
		return
	}
	InvalidateListRow(name)
	MarkMirrorDirty(name)
}

// rowTerminal reports whether a row may be cached: its run has ended and
// nothing on this host is running or admitting it.
func rowTerminal(row Row, result *Result, active bool) bool {
	return !active && result != nil && !result.LaunchUnconfirmed && (result.Closed() || !result.End.IsZero()) && row.Forward == nil
}

// forwardCache is a forwarded run's last remote snapshot, kept once the
// remote run has ended so later lists need not ask its host again.
type forwardCache struct {
	Meta   Meta   `json:"meta"`
	Result Result `json:"result"`
}

const forwardFile = "forward-snapshot.json"

// listForwardTimeout bounds one forwarded run's remote show.
var listForwardTimeout = 5 * time.Second

const listForwardConcurrency = 8

func handleList(q Request, r *Response, occupied map[string]bool) error {
	f := q.Filter
	if err := f.valid(); err != nil {
		return err
	}
	dirs, e := os.ReadDir(Root())
	if e != nil {
		return e
	}
	type forwarded struct {
		index int
		dir   string
		m     Meta
	}
	var pending []forwarded
	for _, d := range dirs {
		if !d.IsDir() || !ValidName(d.Name()) {
			continue
		}
		name := d.Name()
		dir := filepath.Join(Root(), name)
		if q.WorkspaceName == "" {
			r.Names = append(r.Names, name)
		}
		key := ""
		if !occupied[name] {
			key = listCacheKey(dir)
		}
		if row, ok := cachedListRow(name, key); ok {
			if q.WorkspaceName != "" && checkRunWorkspace(q.WorkspaceName, row.Meta) == nil {
				r.Names = append(r.Names, name)
			}
			if checkRunWorkspace(q.WorkspaceName, row.Meta) == nil && f.keep(row) {
				r.Rows = append(r.Rows, row)
			}
			continue
		}
		var m Meta
		if readJSON(filepath.Join(dir, "meta.json"), &m) != nil {
			continue
		}
		if q.WorkspaceName != "" && checkRunWorkspace(q.WorkspaceName, m) == nil {
			r.Names = append(r.Names, name)
		}
		if m.Imported || checkRunWorkspace(q.WorkspaceName, m) != nil {
			continue
		}
		if m.Forward != nil {
			if q.APILocalOnly {
				continue
			}
			var snap forwardCache
			if readJSON(filepath.Join(dir, forwardFile), &snap) == nil && snap.Meta.Name == m.Name {
				// The remote run had ended when last seen; ending is final
				// until a rework, which goes to its own host.
				row := forwardedRow(snap.Meta, snap.Result, false)
				if f.keep(row) {
					r.Rows = append(r.Rows, listRow(row))
				}
				continue
			}
			if !f.metaOK(m) {
				continue
			}
			r.Rows = append(r.Rows, Row{})
			pending = append(pending, forwarded{len(r.Rows) - 1, dir, m})
			continue
		}
		if !f.metaOK(m) {
			continue
		}
		var result Result
		var rp *Result
		if readJSON(filepath.Join(dir, "result.json"), &result) == nil {
			reconcileLaunch(dir, &result)
			rp = &result
		}
		rowActive := occupied[name]
		m.SameHost = m.SameHost || result.SameHost
		row := Row{Kind: "run", Meta: m, State: State(rp, rowActive), PR: result.PR, Head: result.Head, Trace: result.Session, Validation: result.Validation, Error: result.Error, NotifyError: result.NotifyError, Outcome: result.Outcome, Key: result.Key, Question: result.Question, Reason: result.Reason,
			ClosedAt: result.ClosedAt, ClosedBy: result.ClosedBy, ClosedReason: result.ClosedReason, SupersededBy: result.SupersededBy}
		if q.APILocalOnly && result.Stopped {
			row.State = "halted"
		}
		if q.APILocalOnly && rowActive && exists(filepath.Join(dir, "stop")) {
			row.State = "halting"
		}
		// Filters on state run before the secondary files; halting is only
		// ever a refinement of an active, and so visible, row.
		if !rowActive && !f.rowOK(row) {
			continue
		}
		if listDetailHook != nil {
			listDetailHook(name)
		}
		row.Schedule = loadSchedule(dir)
		row.Attention = attentionStatus(dir)
		row.Steer = steerCounts(dir)
		if row.Steer != nil && row.Steer.Halting && rowActive {
			row.State = "halting"
		}
		rec, hasRec := LoadRecoveryRecord(dir)
		row.Recovery = RecoverySummary(rec, hasRec)
		row = listRow(row)
		if !q.APILocalOnly && rowTerminal(row, rp, rowActive) {
			storeListRow(name, key, row)
		}
		if f.rowOK(row) {
			r.Rows = append(r.Rows, row)
		}
	}
	// Forwarded runs: one bounded remote show each, concurrently.
	var wg sync.WaitGroup
	sem := make(chan struct{}, listForwardConcurrency)
	for _, p := range pending {
		wg.Add(1)
		sem <- struct{}{}
		go func(p forwarded) {
			defer func() { <-sem; wg.Done() }()
			ctx, cancel := context.WithTimeout(context.Background(), listForwardTimeout)
			remote, err := routeRPC(ctx, *p.m.Forward, Request{Action: "show", Name: p.m.Name})
			cancel()
			if err != nil {
				row := forwardedRow(p.m, Result{Error: err.Error()}, false)
				row.State = State(nil, false)
				r.Rows[p.index] = listRow(row)
				return
			}
			var m Meta
			var result Result
			_ = json.Unmarshal([]byte(remote.Files["meta.json"]), &m)
			_ = json.Unmarshal([]byte(remote.Files["result.json"]), &result)
			row := forwardedRow(m, result, remote.Active)
			r.Rows[p.index] = listRow(row)
			if !remote.Active && m.Name == p.m.Name && (result.Closed() || !result.End.IsZero()) {
				_ = WriteJSON(filepath.Join(p.dir, forwardFile), forwardCache{Meta: listRow(Row{Meta: m}).Meta, Result: result})
			}
		}(p)
	}
	wg.Wait()
	if len(pending) > 0 {
		rows := r.Rows[:0]
		for _, row := range r.Rows {
			if f.keep(row) {
				rows = append(rows, row)
			}
		}
		r.Rows = rows
	}
	saveListCache()
	return nil
}

func forwardedRow(m Meta, result Result, active bool) Row {
	m.SameHost = m.SameHost || result.SameHost
	return Row{Kind: "run", Meta: m, State: State(&result, active), PR: result.PR, Head: result.Head, Trace: result.Session, Validation: result.Validation, Error: result.Error, NotifyError: result.NotifyError, Outcome: result.Outcome, Key: result.Key, Question: result.Question, Reason: result.Reason,
		ClosedAt: result.ClosedAt, ClosedBy: result.ClosedBy, ClosedReason: result.ClosedReason, SupersededBy: result.SupersededBy}
}
