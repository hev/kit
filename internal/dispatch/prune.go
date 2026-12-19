package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// Pruning removes whole run directories of old terminal runs from Root(), so
// a dispatch host's run store stays bounded once its orders live on the
// hosted service. Every rule is enforced here, on the host that owns the
// directories; callers only choose the age, dry-run and the explicit
// unmirrored override.
//
// A run is eligible only when all of these hold:
//
//   - it is a plain run directory (never orch-NAME, a symlink or a forward
//     stub) with readable meta.json and result.json;
//   - nothing queues, reserves, admits, supervises or halts it;
//   - its state is done (clean exit with an end time) or closed;
//   - its completion time (closed_at for closed, end for done) is older than
//     the retention: directory mtimes move with reindex and journal writes;
//   - this host's hevd acknowledged its current snapshot: .mirror/state has
//     a fingerprint for the same file stamp, nothing is pending in
//     .mirror/dirty, and the record is not active or failing. Only
//     ForceUnmirrored waives this gate, and hygiene never sets it.
const (
	// DefaultPruneAge is the retention hygiene and the CLI use by default.
	DefaultPruneAge = 14 * 24 * time.Hour
	// MinPruneAge refuses retention short enough to race a run's own
	// follow-up (validation, review, rework).
	MinPruneAge = time.Hour
	// prunePassLimit and prunePerCall bound one call's work.
	prunePassLimit = 5 * time.Minute
	prunePerCall   = 256
	// pruneSkipDetail caps the per-run skip reasons a report carries.
	pruneSkipDetail = 200
	pruneTrashDir   = ".prune"
)

// PruneOptions controls one PruneTerminalRuns call.
type PruneOptions struct {
	OlderThan time.Duration
	Now       time.Time
	DryRun    bool
	// ForceUnmirrored deletes eligible runs the mirror never acknowledged.
	ForceUnmirrored bool
	// Limit caps deletions per call (default prunePerCall).
	Limit int
}

// PruneSkip names one kept run and why.
type PruneSkip struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// PruneReport summarizes one call. In a dry run Pruned, BytesFreed and Names
// describe what would be removed.
type PruneReport struct {
	DryRun            bool        `json:"dry_run"`
	OlderThan         string      `json:"older_than"`
	ForceUnmirrored   bool        `json:"force_unmirrored,omitempty"`
	Pruned            int         `json:"pruned"`
	SkippedUnmirrored int         `json:"skipped_unmirrored"`
	SkippedActive     int         `json:"skipped_active"`
	SkippedRecent     int         `json:"skipped_recent"`
	Failed            int         `json:"failed"`
	BytesFreed        int64       `json:"bytes_freed"`
	Names             []string    `json:"names"`
	Skipped           []PruneSkip `json:"skipped,omitempty"`
	// Truncated means the per-call limit or deadline stopped the pass early.
	Truncated bool `json:"truncated,omitempty"`
}

func (r *PruneReport) skip(name, reason string) {
	if len(r.Skipped) < pruneSkipDetail {
		r.Skipped = append(r.Skipped, PruneSkip{Name: name, Reason: reason})
	}
}

// ParsePruneAge reads a retention such as 14d, 36h or 90m.
func ParsePruneAge(value string) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return DefaultPruneAge, nil
	}
	if days, ok := strings.CutSuffix(value, "d"); ok {
		n, err := strconv.ParseUint(days, 10, 16)
		if err != nil {
			return 0, fmt.Errorf("invalid retention %q", value)
		}
		value = strconv.FormatUint(n*24, 10) + "h"
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid retention %q", value)
	}
	if d < MinPruneAge {
		return 0, fmt.Errorf("retention must be at least %s", MinPruneAge)
	}
	return d, nil
}

// FormatPruneAge prints whole days as Nd.
func FormatPruneAge(d time.Duration) string {
	if d > 0 && d%(24*time.Hour) == 0 {
		return strconv.FormatInt(int64(d/(24*time.Hour)), 10) + "d"
	}
	return d.String()
}

type pruneClass int

const (
	pruneEligible pruneClass = iota
	pruneActive
	pruneRecent
	pruneUnmirrored
)

type pruneCandidate struct {
	meta   Meta
	result Result
	dir    os.FileInfo
}

func (c pruneCandidate) same(o pruneCandidate) bool {
	return os.SameFile(c.dir, o.dir) && reflect.DeepEqual(c.meta, o.meta) && reflect.DeepEqual(c.result, o.result)
}

// inspectPrune classifies NAME. It reads, never writes.
func inspectPrune(name string, opts PruneOptions) (pruneCandidate, pruneClass, string) {
	var c pruneCandidate
	if !ValidName(name) || strings.HasPrefix(name, "orch-") {
		return c, pruneActive, "not a run directory"
	}
	dir := filepath.Join(Root(), name)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return c, pruneActive, "not a plain directory"
	}
	c.dir = info
	if compactRead(filepath.Join(dir, "meta.json"), &c.meta) != nil || c.meta.Name != name {
		return c, pruneActive, "unreadable metadata"
	}
	if c.meta.Forward != nil {
		return c, pruneActive, "run moved to another host"
	}
	for _, parent := range []string{filepath.Dir(queuePath(name)), classReservationDir()} {
		if info, err := os.Lstat(parent); !os.IsNotExist(err) && (err != nil || !info.IsDir()) {
			return c, pruneActive, "cannot verify run reservations"
		}
	}
	if !compactAbsent(queuePath(name)) {
		return c, pruneActive, "queued"
	}
	if !compactAbsent(classReservationPath(name)) {
		return c, pruneActive, "reserved"
	}
	for _, file := range []string{"admission.json", "harness.json", "supervisor.json", supervisorLaunchFile, ".compact.lock"} {
		if !compactAbsent(filepath.Join(dir, file)) {
			return c, pruneActive, "active (" + file + ")"
		}
	}
	if counts := steerCounts(dir); counts != nil && counts.Halting {
		return c, pruneActive, "halting"
	}
	if compactRead(filepath.Join(dir, "result.json"), &c.result) != nil {
		return c, pruneActive, "no readable result"
	}
	var completed time.Time
	switch st := State(&c.result, false); st {
	case "done":
		completed = c.result.End
	case StateClosed:
		completed = c.result.ClosedAt
	default:
		return c, pruneActive, "state is " + st
	}
	if v := c.result.Validation; v == "pending" || v == "running" {
		return c, pruneActive, "validation " + v
	}
	if completed.IsZero() {
		return c, pruneActive, "missing completion time"
	}
	if opts.Now.Sub(completed) < opts.OlderThan {
		return c, pruneRecent, "completed " + completed.UTC().Format(time.RFC3339)
	}
	if opts.ForceUnmirrored {
		return c, pruneEligible, ""
	}
	if !compactAbsent(filepath.Join(mirrorDirtyDir(), name)) {
		return c, pruneUnmirrored, "mirror change not yet acknowledged"
	}
	st, ok := loadMirrorState(name)
	switch {
	case !ok:
		return c, pruneUnmirrored, "never mirrored"
	case st.Fingerprint == "" || st.Sent.IsZero():
		return c, pruneUnmirrored, "mirror not acknowledged"
	case st.Active || st.Failures > 0:
		return c, pruneUnmirrored, "mirror record active or failing"
	case st.Stamp != mirrorStamp(name):
		return c, pruneUnmirrored, "mirror behind local files"
	}
	return c, pruneEligible, ""
}

// PruneTerminalRuns removes eligible run directories, bounded by
// opts.Limit and prunePassLimit. A dry run creates, changes and removes
// nothing.
func PruneTerminalRuns(ctx context.Context, opts PruneOptions) (PruneReport, error) {
	if opts.OlderThan <= 0 {
		opts.OlderThan = DefaultPruneAge
	}
	if opts.OlderThan < MinPruneAge {
		return PruneReport{}, fmt.Errorf("retention must be at least %s", MinPruneAge)
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	if opts.Limit <= 0 {
		opts.Limit = prunePerCall
	}
	ctx, cancel := context.WithTimeout(ctx, prunePassLimit)
	defer cancel()
	rep := PruneReport{DryRun: opts.DryRun, OlderThan: FormatPruneAge(opts.OlderThan), ForceUnmirrored: opts.ForceUnmirrored, Names: []string{}}
	if !opts.DryRun {
		// Finish deleting whatever an interrupted call moved aside.
		emptyPruneTrash(ctx)
	}
	var pruned []string
	err := walkCompactRuns(ctx, func(name string) {
		if rep.Truncated {
			return
		}
		c, class, reason := inspectPrune(name, opts)
		switch class {
		case pruneActive:
			rep.SkippedActive++
			rep.skip(name, reason)
			return
		case pruneRecent:
			rep.SkippedRecent++
			return
		case pruneUnmirrored:
			rep.SkippedUnmirrored++
			rep.skip(name, reason)
			return
		}
		if rep.Pruned >= opts.Limit {
			rep.Truncated = true
			return
		}
		dir := filepath.Join(Root(), name)
		size := dirSizeBounded(ctx, dir, 200000)
		if opts.DryRun {
			rep.Pruned++
			rep.BytesFreed += size
			rep.Names = append(rep.Names, name)
			return
		}
		if err := pruneRun(ctx, name, c, opts); err != nil {
			rep.Failed++
			rep.skip(name, err.Error())
			return
		}
		pruned = append(pruned, name)
		rep.Pruned++
		rep.BytesFreed += size
		rep.Names = append(rep.Names, name)
	})
	if len(pruned) > 0 {
		evictListRows(pruned)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		rep.Truncated = true
		err = nil
	}
	return rep, err
}

// pruneRun revalidates NAME under the admission lock, moves its directory
// into Root()/.prune so the name disappears at once, records the tombstone
// in mirror state and then deletes the moved tree.
func pruneRun(ctx context.Context, name string, c pruneCandidate, opts PruneOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Join(Root(), name)
	// Resolve the worktree's repository first so its registration can be
	// pruned once the directory is gone.
	var common string
	if info, err := os.Lstat(filepath.Join(dir, "wt")); err == nil && info.IsDir() {
		common, _ = linkedWorkspace(filepath.Join(dir, "wt"))
	}
	trash, err := pruneTrashRoot()
	if err != nil {
		return err
	}
	unlock, err := compactRollbackLock()
	if err != nil {
		return errors.New("dispatch busy")
	}
	current, class, reason := inspectPrune(name, opts)
	if class != pruneEligible {
		unlock()
		return errors.New("changed before removal: " + reason)
	}
	if !c.same(current) {
		unlock()
		return errors.New("run changed before removal")
	}
	moved := filepath.Join(trash, fmt.Sprintf("%s.%d", name, time.Now().UnixNano()))
	err = os.Rename(dir, moved)
	if err == nil {
		markMirrorPruned(name, opts.Now)
	}
	unlock()
	if err != nil {
		return errors.New("cannot move run directory aside")
	}
	if err := removeTree(trash, moved); err != nil {
		// The name is gone; the next call finishes the deletion.
		return fmt.Errorf("removed from the run list; deletion incomplete: %v", err)
	}
	if common != "" {
		pruneCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, _ = compactGit(pruneCtx, Root(), "--git-dir="+common, "worktree", "prune")
		cancel()
	}
	return nil
}

func pruneTrashRoot() (string, error) {
	trash := filepath.Join(Root(), pruneTrashDir)
	if err := os.Mkdir(trash, 0700); err != nil && !os.IsExist(err) {
		return "", errors.New("cannot prepare prune area")
	}
	info, err := os.Lstat(trash)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("unsafe prune area")
	}
	return trash, nil
}

func emptyPruneTrash(ctx context.Context) {
	trash := filepath.Join(Root(), pruneTrashDir)
	info, err := os.Lstat(trash)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	entries, err := os.ReadDir(trash)
	if err != nil {
		return
	}
	for i, e := range entries {
		if i >= prunePerCall || ctx.Err() != nil {
			return
		}
		_ = removeTree(trash, filepath.Join(trash, e.Name()))
	}
}

// removeTree deletes path, which must sit directly inside parent. Read-only
// trees (Go module caches are 0444 files in 0555 directories) are made
// owner-writable first; symlinks are removed, never followed.
func removeTree(parent, path string) error {
	if filepath.Dir(path) != parent || filepath.Base(path) == ".." || filepath.Base(path) == "." {
		return errors.New("refusing to remove outside the prune area")
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return os.Remove(path)
	}
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	// WalkDir calls fn for a directory before reading it, so a 0555 or 0000
	// directory is opened up before its entries are listed.
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d == nil || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		fi, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		want := fi.Mode().Perm() | 0o600
		if d.IsDir() {
			want |= 0o700
		}
		if want != fi.Mode().Perm() {
			_ = os.Chmod(p, want)
		}
		return nil
	})
	if err := os.RemoveAll(path); err != nil {
		return errors.New("cannot remove pruned directory")
	}
	return nil
}

// markMirrorPruned keeps NAME's acknowledged mirror state as a tombstone, so
// verify never re-queues a record that no longer exists, and drops any
// pending marker a forced prune left behind.
func markMirrorPruned(name string, now time.Time) {
	_ = os.Remove(filepath.Join(mirrorDirtyDir(), name))
	if st, ok := loadMirrorState(name); ok {
		st.Pruned, st.Active = now.UTC(), false
		_ = saveMirrorState(name, st)
	}
}

// evictListRows drops pruned runs from the in-memory and on-disk list cache.
func evictListRows(names []string) {
	listCache.Lock()
	loadListCache()
	for _, name := range names {
		if _, ok := listCache.rows[name]; ok {
			delete(listCache.rows, name)
			listCache.dirty = true
		}
	}
	listCache.Unlock()
	saveListCache()
}

func handlePrune(ctx context.Context, q Request) (Response, error) {
	r := Response{}
	age, err := ParsePruneAge(q.OlderThan)
	if err != nil {
		return r, err
	}
	rep, err := PruneTerminalRuns(ctx, PruneOptions{OlderThan: age, DryRun: q.DryRun, ForceUnmirrored: q.ForceUnmirrored})
	r.Prune = &rep
	return r, err
}
