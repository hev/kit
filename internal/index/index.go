// Package index drives a trace source into a Layer namespace.
//
// The loop is deliberately dull: enumerate units, skip the ones whose signature
// has not moved, parse the rest, chunk them, and upsert in batches. All of the
// interesting decisions were made elsewhere — the turn model in internal/trace,
// the wire in internal/layer — and this is what holds them together.
package index

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/platformops"
	"github.com/hev/kit/internal/redact"
	"github.com/hev/kit/internal/trace"
)

// State records which units have been indexed and at what signature. It is a
// cache, not a record of truth: deleting it re-indexes everything, and because
// chunk ids are content-addressed that is a no-op upsert rather than a
// duplicate archive. That property is why this file can stay this simple.
type State struct {
	path string
	// CaptureScope remembers the configured filter of a named daemon target.
	CaptureScope string            `json:"capture_scope,omitempty"`
	Units        map[string]string `json:"units"` // unit key -> signature
}

func statePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".hev-index-state.json"
	}
	return filepath.Join(home, ".hev", "index-state.json")
}

// ResetState forgets which units were indexed, so the next run sends them all
// again. It is for when the archive those signatures describe is gone.
func ResetState() error {
	if err := os.Remove(statePath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func LoadState() *State {
	return LoadStateAt(statePath())
}

func LoadStateAt(path string) *State {
	s := &State{Units: map[string]string{}, path: path}
	b, err := os.ReadFile(path)
	if err != nil {
		return s
	}
	if json.Unmarshal(b, s) != nil || s.Units == nil {
		s.Units = map[string]string{}
	}
	return s
}

func (s *State) Save() error {
	p := s.path
	if p == "" {
		p = statePath()
	}
	if err := platformops.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return platformops.WriteFileAtomic(p, b, 0o600)
}

// Options tune one run.
type Options struct {
	// MigrateArchive authorizes the historical redaction migration, which
	// deletes and rebuilds archive sessions (including those whose source
	// transcripts are gone). Only an explicit `hev index` sets it. Left false,
	// as in the daemon and any new caller, Run defers the migration, reports
	// Report.MigrationPending, and never deletes: new/changed units still use
	// the current scrubber.
	MigrateArchive bool
	// AllowSourceLoss lets the migration remove sessions whose source
	// transcripts are missing. Without it the migration aborts before deleting
	// anything and the rows stay unscrubbed.
	AllowSourceLoss bool
	// Tiers to index. Empty means text and tool_use — the two that are prose
	// and intent. tool_result is 44% of the chunks in a real corpus and is the
	// least of what anyone searches for, so it is opt-in rather than the
	// default someone discovers on their bill.
	Tiers []trace.Tier
	// BatchRows caps rows per upsert.
	BatchRows int
	// Limit caps units processed, for a first look at a big tree.
	Limit int
	// Force ignores recorded signatures.
	Force bool
	// DryRun parses and chunks but writes nothing.
	DryRun bool
	// ReadSide writes only the blocks and sessions namespaces and leaves the
	// chunk namespace alone. A chunk write is an embedding, so a backfill of
	// the read side over an already-searchable archive should not pay for
	// one; pair it with Force, since an unchanged unit is otherwise skipped.
	ReadSide bool
	// Workers bounds concurrent read-side units; zero or one is sequential.
	Workers int
	// Attribution is applied to every row — the factory join, when the caller
	// knows it.
	Attribution func(t trace.Turn) (instance, plan, rfc, issue, pr string)
	// Progress is called once per unit.
	Progress func(done, total int, unit string)
	// RepoURL resolves the origin for a working directory. Tests can replace
	// the git lookup; nil uses `git remote get-url origin`.
	RepoURL func(workdir string) string
	// Context stops between units. Clients with remote stores should also
	// bind their requests to this context.
	Context context.Context
	// FilterTurns selects sessions before any image, chunk or read-side write.
	FilterTurns func([]trace.Turn) []trace.Turn
	// Select, when set, keeps only the units it accepts: a bounded backfill
	// names the transcripts it covers.
	Select func(trace.Unit) bool
	// Done, when set, is called after each unit whose rows all landed (never
	// on a dry run): a resumable backfill journals it.
	Done func(trace.Unit)
	// Images is where image bytes from transcripts are kept on this host,
	// in either storage mode. Nil stores none; markers and metadata are
	// written either way. A dry run never stores.
	Images *trace.ImageCapture
}

// Report is what a run did.
type Report struct {
	MigrationPending    bool
	UnitsSeen           int
	UnitsIndexed        int
	UnitsSkipped        int
	Turns               int
	Chunks              int
	Blocks              int
	Sessions            int
	RowsUpserted        int
	BlockRowsUpserted   int
	SessionRowsUpserted int
	EmbeddingTokens     int
	Images              trace.ImageStats
	Redactions          redact.Counts
	Errors              []string
	// RemovedMissingSessions are historical sessions removed by upgrade whose
	// source transcripts no longer exist and therefore could not be rebuilt.
	RemovedMissingSessions []string
}

// Summarize reads every source unit and writes only session rows. Keeping this
// separate from Run avoids rewriting chunks and whole blocks merely to fill a
// scalar session attribute (and lets it bypass the unchanged-unit cache).
func summarizeSource(src trace.Source, cl Archive, batchRows int, repoURL func(string) string, sessionIDs map[string]bool, summarize func(trace.SessionRow) (string, error), progress func(done, total int, unit string)) (*Report, error) {
	scrubber, err := redact.Load()
	if err != nil {
		return nil, fmt.Errorf("load redaction: %w", err)
	}
	if batchRows <= 0 {
		batchRows = 200
	}
	if repoURL == nil {
		repoURL = cachedRepoURL()
	}
	units, err := src.Units()
	if err != nil {
		return nil, fmt.Errorf("enumerate units: %w", err)
	}
	sort.Slice(units, func(i, j int) bool { return units[i].Key < units[j].Key })
	rep := &Report{UnitsSeen: len(units), Redactions: redact.Counts{}}
	for i, u := range units {
		if progress != nil {
			progress(i+1, len(units), u.Key)
		}
		turns, err := src.Read(u)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%s: %v", u.Key, err))
			continue
		}
		// Summaries write no blocks: release image bytes without storing.
		_, _ = trace.CaptureImages(turns, nil)
		rep.Redactions.Add(scrubber.Turns(turns))
		sessions := trace.Sessions(turns, repoURL, layer.Hostname())
		if sessionIDs != nil {
			selected := sessions[:0]
			for _, session := range sessions {
				if sessionIDs[session.SessionID] {
					selected = append(selected, session)
				}
			}
			sessions = selected
		}
		failed := false
		for i := range sessions {
			if strings.TrimSpace(sessions[i].Summary) != "" {
				continue
			}
			summary, err := summarize(sessions[i])
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("%s summary: %v", sessions[i].SessionID, err))
				failed = true
				continue
			}
			clean, counts := scrubber.Text(summary)
			rep.Redactions.Add(counts)
			sessions[i].Summary = clean
		}
		for start := 0; start < len(sessions); start += batchRows {
			end := start + batchRows
			if end > len(sessions) {
				end = len(sessions)
			}
			res, err := cl.PatchSessionSummaries(sessions[start:end])
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("%s sessions: %v", u.Key, err))
				failed = true
				break
			}
			rep.SessionRowsUpserted += res.RowsUpserted
		}
		rep.Sessions += len(sessions)
		if !failed && len(sessions) > 0 {
			rep.UnitsIndexed++
		}
	}
	return rep, nil
}

// Run indexes a source into a namespace.
func run(src trace.Source, cl Archive, st *State, opt Options) (*Report, error) {
	return runUnits(src, cl, st, opt, nil, nil)
}

// sourceAt supplies the native reader and scoped signatures for a merged scan.
func runUnits(src trace.Source, cl Archive, st *State, opt Options, units []trace.Unit, sourceAt func(int) (trace.Source, *State)) (*Report, error) {
	scrubber, err := redact.Load()
	if err != nil {
		return nil, fmt.Errorf("load redaction: %w", err)
	}
	if opt.Workers < 0 || opt.Workers > 8 || (opt.Workers > 1 && !opt.ReadSide) {
		return nil, fmt.Errorf("workers must be 0–8 and parallel workers require read-side mode")
	}
	if opt.BatchRows <= 0 || opt.BatchRows > layer.MaxEmbeddedWriteRows {
		opt.BatchRows = layer.MaxEmbeddedWriteRows
	}
	if len(opt.Tiers) == 0 {
		opt.Tiers = []trace.Tier{trace.TierText, trace.TierToolUse}
	}
	want := map[string]bool{}
	for _, t := range opt.Tiers {
		want[t.String()] = true
	}
	if opt.RepoURL == nil {
		opt.RepoURL = cachedRepoURL()
	}

	if sourceAt == nil {
		units, err = src.Units()
		if err != nil {
			return nil, fmt.Errorf("enumerate units: %w", err)
		}
		sort.Slice(units, func(i, j int) bool { return units[i].Key < units[j].Key })
	}
	if opt.Select != nil {
		units = selectUnits(units, opt.Select)
	}
	if opt.Limit > 0 && len(units) > opt.Limit {
		units = units[:opt.Limit]
	}

	if opt.Workers > 1 {
		return runReadSideWorkers(src, cl, st, opt, units)
	}
	rep := &Report{UnitsSeen: len(units), Redactions: redact.Counts{}}
	for i, u := range units {
		if opt.Context != nil && opt.Context.Err() != nil {
			return rep, opt.Context.Err()
		}
		if opt.Progress != nil {
			opt.Progress(i+1, len(units), u.Key)
		}
		src, st := src, st
		if sourceAt != nil {
			src, st = sourceAt(i)
		}
		if !opt.Force && u.Signature != "" && st.Units[u.Key] == u.Signature {
			rep.UnitsSkipped++
			continue
		}

		turns, err := src.Read(u)
		if err != nil {
			// One unreadable transcript must not sink a run over thousands.
			rep.Errors = append(rep.Errors, fmt.Sprintf("%s: %v", u.Key, err))
			continue
		}

		if opt.FilterTurns != nil {
			turns = opt.FilterTurns(turns)
			if len(turns) == 0 {
				if !opt.DryRun && u.Signature != "" {
					st.Units[u.Key] = u.Signature
				}
				continue
			}
		}

		// Images first: bytes go to this host's blob store (never to the
		// archive rows), and markers are final before redaction and chunking.
		capture := opt.Images
		if opt.DryRun {
			capture = nil
		}
		images, err := trace.CaptureImages(turns, capture)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Sprintf("%s: %v", u.Key, err))
			continue
		}
		rep.Images.Add(images)

		rep.Redactions.Add(scrubber.Turns(turns))
		// A dry run has no client, and chunks at the ceiling a full model takes.
		chunkRunes := trace.MaxRunes
		if !absent(cl) {
			chunkRunes = cl.ChunkRunes()
		}
		attribute := unitAttribution(opt.Attribution)
		var batch []layer.Row
		flush := func() error {
			if len(batch) == 0 || opt.DryRun || opt.ReadSide {
				batch = batch[:0]
				return nil
			}
			res, err := cl.Write(batch)
			if err != nil {
				return err
			}
			rep.RowsUpserted += res.RowsUpserted
			rep.EmbeddingTokens += res.EmbeddingTokens
			batch = batch[:0]
			return nil
		}

		failed := false
		// Content-addressed ids collapse identical blocks in the same turn
		// (two copies of one image placeholder, say) to a single row. That is
		// the intended dedup, but turbopuffer rejects an upsert that carries
		// the same id twice, which dropped the whole unit, so keep the first.
		seen := map[string]bool{}
		for _, t := range turns {
			rep.Turns++
			if opt.ReadSide {
				continue
			}
			for _, c := range trace.ChunksMax(t, chunkRunes) {
				if !want[c.Tier] || seen[c.ID] {
					continue
				}
				seen[c.ID] = true
				rep.Chunks++
				row := layer.RowOf(c)
				a := attribute(t)
				row.DispatchTag = a.tag
				row.Order, row.Issue = a.order, a.issue
				row.Sender = a.sender
				row.Instance, row.Plan, row.RFC, row.PR = a.instance, a.plan, a.rfc, a.pr
				batch = append(batch, row)
				if len(batch) >= opt.BatchRows {
					if err := flush(); err != nil {
						rep.Errors = append(rep.Errors, fmt.Sprintf("%s: %v", u.Key, err))
						failed = true
						break
					}
				}
			}
			if failed {
				break
			}
		}
		if !failed {
			if err := flush(); err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("%s: %v", u.Key, err))
				failed = true
			}
		}
		if !failed {
			blocks := trace.Blocks(turns)
			rep.Blocks += len(blocks)
			for start := 0; start < len(blocks); start += opt.BatchRows {
				end := start + opt.BatchRows
				if end > len(blocks) {
					end = len(blocks)
				}
				if opt.DryRun {
					continue
				}
				res, err := cl.WriteBlocks(blocks[start:end])
				if err != nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("%s blocks: %v", u.Key, err))
					failed = true
					break
				}
				rep.BlockRowsUpserted += res.RowsUpserted
			}
		}
		if !failed {
			sessions := trace.Sessions(turns, opt.RepoURL, layer.Hostname())
			for i := range sessions {
				a := attribute(trace.Turn{SessionID: sessions[i].SessionID, Workdir: sessions[i].Workdir})
				sessions[i].DispatchTag = a.tag
				sessions[i].Order, sessions[i].Issue = a.order, a.issue
				sessions[i].Sender = a.sender
				sessionContext(&sessions[i])
				sessionTrace(&sessions[i])
				sessionStartContext(&sessions[i], "", func(p string) string {
					clean, counts := scrubber.Text(p)
					rep.Redactions.Add(counts)
					return clean
				})
			}
			if !opt.DryRun {
				for i := range sessions {
					NewGitEnricher().Enrich(context.Background(), &sessions[i], turns)
				}
			}
			rep.Sessions += len(sessions)
			for start := 0; start < len(sessions); start += opt.BatchRows {
				end := start + opt.BatchRows
				if end > len(sessions) {
					end = len(sessions)
				}
				if opt.DryRun {
					continue
				}
				res, err := cl.WriteSessions(sessions[start:end])
				if err != nil {
					rep.Errors = append(rep.Errors, fmt.Sprintf("%s sessions: %v", u.Key, err))
					failed = true
					break
				}
				rep.SessionRowsUpserted += res.RowsUpserted
			}
		}

		// A unit is recorded only when all of it landed. A partially written
		// unit stays unrecorded and is retried next run, where the
		// content-addressed ids make the rows that did land free to rewrite.
		if !failed {
			rep.UnitsIndexed++
			if u.Signature != "" && !opt.DryRun {
				st.Units[u.Key] = u.Signature
			}
			if opt.Done != nil && !opt.DryRun {
				opt.Done(u)
			}
		}
	}
	return rep, nil
}

func selectUnits(units []trace.Unit, keep func(trace.Unit) bool) []trace.Unit {
	out := units[:0:0]
	for _, u := range units {
		if keep(u) {
			out = append(out, u)
		}
	}
	return out
}

func cachedRepoURL() func(string) string {
	cache := map[string]string{}
	return func(workdir string) string {
		if url, ok := cache[workdir]; ok {
			return url
		}
		if workdir == "" {
			return ""
		}
		out, err := exec.Command("git", "-C", workdir, "remote", "get-url", "origin").Output()
		if err != nil {
			cache[workdir] = ""
			return ""
		}
		url := strings.TrimSpace(string(out))
		cache[workdir] = url
		return url
	}
}
