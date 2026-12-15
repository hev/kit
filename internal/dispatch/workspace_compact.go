package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/hev/kit/internal/platformops"
)

func withinWorkspaceHome(home, path string) bool {
	rel, err := filepath.Rel(home, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Inspect one component at a time so an out-of-home symlink is refused before
// even statting its destination (in particular an offline /Volumes mount).
func workspaceHomePath(home, path string) (string, error) {
	unsafePath := errors.New("checkout and Git administration must resolve inside HOME")
	path = filepath.Clean(path)
	for hops := 0; hops < 40; hops++ {
		if !withinWorkspaceHome(home, path) {
			return "", unsafePath
		}
		rel, _ := filepath.Rel(home, path)
		parts := strings.Split(rel, string(filepath.Separator))
		next := home
		redirected := false
		for i, part := range parts {
			next = filepath.Join(next, part)
			info, err := os.Lstat(next)
			if err != nil {
				return "", unsafePath
			}
			if info.Mode()&os.ModeSymlink == 0 {
				continue
			}
			link, err := os.Readlink(next)
			if err != nil {
				return "", unsafePath
			}
			if !filepath.IsAbs(link) {
				link = filepath.Join(filepath.Dir(next), link)
			}
			path = filepath.Join(append([]string{link}, parts[i+1:]...)...)
			redirected = true
			break
		}
		if !redirected {
			return path, nil
		}
	}
	return "", unsafePath
}

func linkedWorkspace(wt string) (string, error) {
	unsafePath := errors.New("worktree Git administration must resolve inside HOME")
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", unsafePath
	}
	dotgit := filepath.Join(wt, ".git")
	resolved, err := workspaceHomePath(home, dotgit)
	if err != nil || resolved != dotgit {
		return "", unsafePath
	}
	b, err := readWorkspacePointer(dotgit)
	gitdir, valid := strings.CutPrefix(b, "gitdir: ")
	if err != nil || !valid || gitdir == "" {
		return "", unsafePath
	}
	resolve := func(base, pointer string) (string, error) {
		if pointer == "" {
			return "", unsafePath
		}
		if !filepath.IsAbs(pointer) {
			pointer = filepath.Join(base, pointer)
		}
		return workspaceHomePath(home, pointer)
	}
	gitdir, err = resolve(wt, gitdir)
	if err != nil {
		return "", err
	}
	backlink, err := readWorkspacePointer(filepath.Join(gitdir, "gitdir"))
	if err != nil {
		return "", unsafePath
	}
	registered, err := resolve(gitdir, backlink)
	if err != nil || registered != dotgit {
		return "", unsafePath
	}
	commonFile, err := workspaceHomePath(home, filepath.Join(gitdir, "commondir"))
	if err != nil {
		return "", err
	}
	b, err = readWorkspacePointer(commonFile)
	if err != nil {
		return "", unsafePath
	}
	common, err := resolve(gitdir, b)
	if err != nil {
		return "", err
	}
	if filepath.Dir(gitdir) != filepath.Join(common, "worktrees") {
		return "", unsafePath
	}
	return common, nil
}

func readWorkspacePointer(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8192 {
		return "", errors.New("invalid Git checkout pointer")
	}
	b, err := os.ReadFile(path)
	return strings.TrimRight(string(b), "\r\n"), err
}

// Git probes must respect the pass deadline and leave the index alone on dry runs.
func compactGit(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := helperCommand(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	return strings.TrimRight(string(out), "\r\n"), err
}

func workspaceHead(ctx context.Context, wt string, m Meta) (string, error) {
	head, err := compactGit(ctx, wt, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", errors.New("cannot read checkout HEAD")
	}
	branch, err := compactGit(ctx, wt, "symbolic-ref", "--quiet", "HEAD")
	if m.Parent != "" && err != nil && head == m.Revision {
		return head, nil
	}
	if err != nil || branch != "refs/heads/"+m.Branch {
		return "", errors.New("worktree is not on the dispatch branch")
	}
	return head, nil
}

// checkCompactWorkspace validates every safety guard required before removing
// a dispatch run's worktree. When dryRun is true it avoids mutating remote-tracking
// refs (skipping git fetch) so dry-run mutates zero files.
func checkCompactWorkspace(ctx context.Context, dir string, m Meta, dryRun bool) (string, string, error) {
	wt := filepath.Join(dir, "wt")
	common, err := linkedWorkspace(wt)
	if err != nil {
		return "", "", err
	}
	if _, err := workspaceRestoreRepo(m, common); err != nil {
		return "", "", err
	}
	head, err := workspaceHead(ctx, wt, m)
	if err != nil {
		return "", "", err
	}

	if head != m.WorkspaceBase {
		if !dryRun {
			if _, err = compactGit(ctx, wt, "fetch", "--no-tags", "--prune", "--refmap=", "origin", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
				return "", "", errors.New("cannot verify checkout HEAD on origin")
			}
		}
		refs, err := compactGit(ctx, wt, "for-each-ref", "--contains="+head, "--count=1", "refs/remotes/origin/")
		if err != nil || refs == "" {
			return "", "", errors.New("checkout HEAD is unpushed")
		}
	}
	status, err := compactGit(ctx, wt, "-c", "core.fsmonitor=false", "status", "--porcelain=v1", "--untracked-files=no", "--ignore-submodules=none")
	if err != nil {
		return "", "", errors.New("cannot inspect tracked checkout changes")
	}
	if status != "" {
		return "", "", errors.New("checkout has uncommitted source changes")
	}
	flags, err := compactGit(ctx, wt, "ls-files", "-v", "-z")
	if err != nil {
		return "", "", errors.New("cannot inspect checkout index")
	}
	for _, entry := range strings.Split(flags, "\x00") {
		if entry != "" && (entry[0] == 'S' || (entry[0] >= 'a' && entry[0] <= 'z')) {
			return "", "", errors.New("checkout index hides tracked files from status")
		}
	}
	untracked, err := compactGit(ctx, wt, "ls-files", "--others", "--directory", "--no-empty-directory", "-z")
	if err != nil {
		return "", "", errors.New("cannot inspect untracked checkout files")
	}
	for _, path := range strings.Split(untracked, "\x00") {
		if path != "" && !strings.HasPrefix(path, "target/") && !strings.HasPrefix(path, "node_modules/") {
			return "", "", errors.New("checkout has untracked source files")
		}
	}
	return common, head, nil
}

// A run lock spans removal. Admission, amend and clean probe it without
// waiting while holding root. New runs cannot reuse an existing directory.
func lockCheckout(dir string) (func(), error) {
	release, err := platformops.LockPath(filepath.Join(dir, ".compact.lock"), true)
	if err != nil {
		return nil, errors.New("checkout busy or unavailable")
	}
	return release, nil
}

func checkCheckoutIdle(dir string) error {
	if _, err := os.Lstat(filepath.Join(dir, ".compact.lock")); os.IsNotExist(err) {
		return nil
	}
	release, err := lockCheckout(dir)
	if err == nil {
		release()
	}
	return err
}

var (
	errCompactQueued = errors.New("run is queued")
	errCompactActive = errors.New("run is active or reserved")
)

type compactCandidate struct {
	meta   Meta
	result Result
	tree   os.FileInfo
}

func compactAbsent(path string) bool {
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
}

func compactRead(path string, dst any) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 16<<20 {
		return errors.New("invalid run record")
	}
	return readJSON(path, dst)
}

// Only check this name. Even malformed reservation records fence deletion.
// The exiting supervisor may compact its own finished attempt.
func inspectCandidate(dir string, auto bool) (compactCandidate, error) {
	var c compactCandidate
	name := filepath.Base(dir)
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return c, errors.New("cannot resolve HOME")
	}
	if path, err := workspaceHomePath(home, dir); err != nil || path != dir {
		return c, errors.New("unsafe run directory")
	}
	if compactRead(filepath.Join(dir, "meta.json"), &c.meta) != nil || c.meta.Name != name {
		return c, errors.New("unreadable metadata")
	}
	if c.meta.Forward != nil {
		return c, errors.New("run moved to another host")
	}
	for _, parent := range []string{filepath.Dir(queuePath(name)), classReservationDir()} {
		if info, err := os.Lstat(parent); !os.IsNotExist(err) && (err != nil || !info.IsDir()) {
			return c, errors.New("cannot verify run reservations")
		}
	}
	if !compactAbsent(queuePath(name)) {
		return c, errCompactQueued
	}
	if !compactAbsent(classReservationPath(name)) {
		return c, errors.New("run is reserved")
	}
	for _, file := range []string{"admission.json", "harness.json", supervisorLaunchFile} {
		if !compactAbsent(filepath.Join(dir, file)) {
			return c, errCompactActive
		}
	}
	sup := filepath.Join(dir, "supervisor.json")
	if auto {
		var pid pidRecord
		if compactRead(sup, &pid) != nil || pid.PID != os.Getpid() || !compactAbsent(filepath.Join(dir, "stop")) {
			return c, errors.New("supervisor changed or stopping")
		}
	} else if !compactAbsent(sup) {
		return c, errCompactActive
	}
	if compactRead(filepath.Join(dir, "result.json"), &c.result) != nil {
		return c, errors.New("unreadable result")
	}
	if c.result.LaunchUnconfirmed {
		return c, errors.New("run launch is unconfirmed")
	}
	if auto && (c.meta.WorkspaceCap == 0 || State(&c.result, false) != "done") {
		return c, errors.New("run no longer eligible")
	}
	c.tree, err = os.Lstat(filepath.Join(dir, "wt"))
	if err != nil || !c.tree.IsDir() {
		return c, errors.New("unsafe or missing checkout")
	}
	return c, nil
}

func (c compactCandidate) recheck(dir string, auto bool) error {
	current, err := inspectCandidate(dir, auto)
	if err != nil {
		return err
	}
	if !os.SameFile(c.tree, current.tree) || !reflect.DeepEqual(c.meta, current.meta) || !reflect.DeepEqual(c.result, current.result) {
		return errors.New("run changed during compaction")
	}
	return nil
}

type compactMode int

const (
	compactManual compactMode = iota
	compactAuto
	compactHygiene
	compactPreview
)

func compactWorkspace(ctx context.Context, dir string, c compactCandidate, mode compactMode) error {
	m := c.meta
	wt := filepath.Join(dir, "wt")
	dry, auto := mode == compactPreview, mode == compactAuto
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.recheck(dir, auto); err != nil {
		return err
	}
	if !dry {
		if err := checkCheckoutIdle(dir); err != nil {
			return err
		}
	}
	if counts := steerCounts(dir); counts != nil && counts.Halting {
		return errors.New("run is halting")
	}
	common, head, err := checkCompactWorkspace(ctx, dir, m, dry)
	if err != nil || dry {
		return err
	}
	ignore, err := os.CreateTemp(dir, "workspace-excludes-")
	if err != nil {
		return errors.New("cannot prepare checkout compaction")
	}
	defer os.Remove(ignore.Name())
	_, err = ignore.WriteString("/target/\n/node_modules/\n")
	closeErr := ignore.Close()
	if err != nil || closeErr != nil {
		return errors.New("cannot prepare checkout compaction")
	}
	if verified, err := linkedWorkspace(wt); err != nil || verified != common {
		return errors.New("checkout registration changed during compaction")
	}
	if current, err := workspaceHead(ctx, wt, m); err != nil || current != head {
		return errors.New("checkout HEAD changed during compaction")
	}
	// Stage the recovery marker outside root. A unique file avoids sharing
	// meta.json.tmp with admission or following a stale temporary symlink.
	m.Compacted, m.HeadSHA = true, head
	marker, err := os.CreateTemp(dir, ".compact-meta-*")
	if err != nil {
		return errors.New("cannot stage checkout metadata")
	}
	defer os.Remove(marker.Name())
	encoder := json.NewEncoder(marker)
	encoder.SetIndent("", "  ")
	err = encoder.Encode(m)
	if closeErr := marker.Close(); err != nil || closeErr != nil {
		return errors.New("cannot stage checkout metadata")
	}
	if counts := steerCounts(dir); counts != nil && counts.Halting {
		return errors.New("run is halting")
	}
	if mode == compactManual || auto {
		cfg, pro, err := workspacePolicy()
		if err != nil {
			return err
		}
		if !pro || (auto && !cfg.WorkspacePolicy.AutoCompactDone) {
			return errWorkspaceLicense
		}
	}
	release, err := c.commit(ctx, dir, mode, marker.Name())
	if err != nil {
		return err
	}
	defer release()
	if _, err = compactGit(ctx, dir, "--git-dir="+common, "-c", "core.excludesFile="+ignore.Name(), "worktree", "remove", "--", wt); err != nil {
		if _, statErr := os.Lstat(wt); statErr == nil {
			// Preserve any concurrent adoption or validation metadata.
			rollback, err := compactRollbackLock()
			if err != nil {
				return errors.New("cannot lock dispatch to restore checkout metadata")
			}
			defer rollback()
			var current Meta
			path := filepath.Join(dir, "meta.json")
			if compactRead(path, &current) != nil {
				return errors.New("cannot read checkout metadata")
			}
			current.Compacted, current.HeadSHA = c.meta.Compacted, c.meta.HeadSHA
			if !compactAbsent(path+".tmp") || WriteJSON(path, current) != nil {
				return errors.New("cannot restore checkout metadata")
			}
		}
		return errors.New("Git refused to remove the checkout")
	}
	return nil
}

// commit revalidates the snapshot under the admission lock, then hands
// ownership to a per-run lock before Git starts. Both locks are nonblocking.
func (c compactCandidate) commit(ctx context.Context, dir string, mode compactMode, marker string) (func(), error) {
	unlock, err := tryWorkspaceDispatchLock()
	if err != nil {
		return nil, errors.New("dispatch busy")
	}
	defer unlock()
	if err := c.recheck(dir, mode == compactAuto); err != nil {
		return nil, err
	}
	if (mode == compactManual || mode == compactAuto) && !workspaceEntitled(time.Now()) {
		return nil, errWorkspaceLicense
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, err := lockCheckout(dir)
	if err != nil {
		return nil, err
	}
	if err := os.Rename(marker, filepath.Join(dir, "meta.json")); err != nil {
		release()
		return nil, errors.New("cannot record checkout compaction")
	}
	return release, nil
}

// A brief collision with an unrelated RPC should not strand the recovery
// marker on a checkout Git refused to remove. Never wait with root held.
func compactRollbackLock() (func(), error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		unlock, err := tryWorkspaceDispatchLock()
		if err == nil || time.Now().After(deadline) {
			return unlock, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Validate the repository that reopen will use before dropping the checkout.
// The common directory itself is enough for a bare repository.
func workspaceRestoreRepo(m Meta, common string) (string, error) {
	refusal := errors.New("cannot resolve checkout recovery repository inside HOME")
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", refusal
	}
	repo, err := workspaceHomePath(home, m.ResolvedRepo)
	if err != nil {
		return "", refusal
	}
	if repo == common {
		return repo, nil
	}
	// A conventional clone's Git directory must stay inside HOME too.
	dotgit, err := workspaceHomePath(home, filepath.Join(repo, ".git"))
	if err != nil {
		// Explicit bare repositories have no .git entry.
		if info, statErr := os.Lstat(filepath.Join(repo, "HEAD")); statErr == nil && info.Mode().IsRegular() && common == "" {
			return repo, nil
		}
		return "", refusal
	}
	info, err := os.Lstat(dotgit)
	if err != nil {
		return "", refusal
	}
	if !info.IsDir() {
		dotgit, err = linkedWorkspace(repo)
		if err != nil {
			return "", refusal
		}
	}
	if common != "" && dotgit != common {
		return "", refusal
	}
	return repo, nil
}

func restoreWorkspace(dir string, m *Meta) error {
	if !m.Compacted {
		return nil
	}
	wt := filepath.Join(dir, "wt")
	if _, err := os.Lstat(wt); os.IsNotExist(err) {
		repo, err := workspaceRestoreRepo(*m, "")
		if err != nil {
			return err
		}
		home, _ := os.UserHomeDir()
		if _, err := workspaceHomePath(home, dir); err != nil {
			return err
		}
		args := []string{"worktree", "add", "--", wt, m.Branch}
		if m.Parent == "" {
			ref, err := command(repo, "git", "rev-parse", "--verify", "refs/heads/"+m.Branch+"^{commit}")
			if err != nil || ref != m.HeadSHA {
				return errors.New("dispatch branch no longer points to the recorded HEAD")
			}
		} else {
			args = []string{"worktree", "add", "--detach", "--", wt, m.HeadSHA}
		}
		if _, err := command(repo, append([]string{"git"}, args...)...); err != nil {
			return errors.New("cannot restore the recorded worktree")
		}
	}
	if head, err := workspaceHead(context.Background(), wt, *m); err != nil || head != m.HeadSHA {
		return errors.New("restored worktree does not match the recorded HEAD")
	}
	m.Compacted = false
	if err := WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
		return errors.New("cannot record checkout restoration")
	}
	return nil
}

const compactPassLimit = 5 * time.Minute

func compactDispatch(name string, all bool) (string, error) {
	if !workspaceEntitled(time.Now()) {
		return "", errWorkspaceLicense
	}
	ctx, cancel := context.WithTimeout(context.Background(), compactPassLimit)
	defer cancel()
	compact := func(name string) error {
		dir := filepath.Join(Root(), name)
		if _, pro, err := workspacePolicy(); err != nil {
			return err
		} else if !pro {
			return errWorkspaceLicense
		}
		c, err := inspectCandidate(dir, false)
		if err != nil {
			if c.meta.Compacted && compactAbsent(filepath.Join(dir, "wt")) {
				return nil
			}
			return err
		}
		return compactWorkspace(ctx, dir, c, compactManual)
	}
	if !all {
		if err := compact(name); err != nil {
			return "", err
		}
		return "compacted " + name, nil
	}
	var lines []string
	err := walkCompactRuns(ctx, func(name string) {
		if err := compact(name); err != nil {
			lines = append(lines, fmt.Sprintf("kept %s: %v", name, err))
		} else {
			lines = append(lines, "compacted "+name)
		}
	})
	return strings.Join(lines, "\n"), err
}

func autoCompactDone(dir string) {
	c, err := inspectCandidate(dir, true)
	if err != nil {
		return
	}
	if cfg, pro, err := workspacePolicy(); err != nil || !pro || !cfg.WorkspacePolicy.AutoCompactDone {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), compactPassLimit)
	defer cancel()
	if err := compactWorkspace(ctx, dir, c, compactAuto); err != nil {
		if log, openErr := os.OpenFile(filepath.Join(dir, "log"), os.O_APPEND|os.O_WRONLY, 0600); openErr == nil {
			_, _ = fmt.Fprintln(log, "worktree kept:", err)
			_ = log.Close()
		}
	}
}

// Stream the inventory without the admission lock or a whole-root allocation.
func walkCompactRuns(ctx context.Context, visit func(string)) error {
	root := Root()
	home, err := os.UserHomeDir()
	if compactAbsent(root) {
		return nil
	}
	if path, pathErr := workspaceHomePath(home, root); err != nil || pathErr != nil || path != root {
		return errors.New("unsafe dispatch root")
	}
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return errors.New("invalid dispatch root")
	}
	f, err := os.Open(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return errors.New("cannot list runs for compaction")
	}
	defer f.Close()
	for ctx.Err() == nil {
		entries, err := f.ReadDir(128)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errors.New("cannot list runs for compaction")
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() && ValidName(entry.Name()) && !compactAbsent(filepath.Join(root, entry.Name(), "meta.json")) {
				visit(entry.Name())
			}
		}
	}
	return ctx.Err()
}

// CompactOptions controls age-bounded compaction of ended dispatch runs.
type CompactOptions struct {
	OlderThan time.Duration
	Now       time.Time
	DryRun    bool
}

// CompactAction describes the outcome for one inspected dispatch run.
type CompactAction struct {
	Name       string `json:"name"`
	State      string `json:"state"`
	Action     string `json:"action"` // "compacted", "would_compact", "kept"
	Reason     string `json:"reason,omitempty"`
	BytesFreed int64  `json:"bytes_freed,omitempty"`
}

// CompactReport summarizes a CompactEndedRuns pass.
type CompactReport struct {
	Compacted  []string        `json:"compacted"`
	Kept       []CompactAction `json:"kept,omitempty"`
	Actions    []CompactAction `json:"actions,omitempty"`
	BytesFreed int64           `json:"bytes_freed"`
}

// CompactEndedRuns compacts ended dispatch runs (done, failed, closed) older
// than opts.OlderThan while strictly reusing compactWorkspace's safety guards.
// Active/running, queued, recent, dirty, unpushed, and out-of-home worktrees
// are always kept. In DryRun mode, zero files are created or modified.
func CompactEndedRuns(opts CompactOptions) (CompactReport, error) {
	return CompactEndedRunsContext(context.Background(), opts)
}

// CompactEndedRunsContext stops scanning when the caller cancels the pass.
func CompactEndedRunsContext(ctx context.Context, opts CompactOptions) (CompactReport, error) {
	return compactEndedRuns(ctx, opts, dirSizeBounded)
}

func compactEndedRuns(ctx context.Context, opts CompactOptions, size func(context.Context, string, int) int64) (CompactReport, error) {
	ctx, cancel := context.WithTimeout(ctx, compactPassLimit)
	defer cancel()
	rep := CompactReport{Compacted: []string{}}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	err := walkCompactRuns(ctx, func(name string) {
		dir := filepath.Join(Root(), name)
		wt := filepath.Join(dir, "wt")
		if compactAbsent(wt) {
			return
		}
		c, err := inspectCandidate(dir, false)
		st := State(&c.result, false)
		keep := func(reason string) {
			act := CompactAction{Name: name, State: st, Action: "kept", Reason: reason}
			rep.Kept = append(rep.Kept, act)
			rep.Actions = append(rep.Actions, act)
		}
		if err != nil {
			switch err {
			case errCompactQueued:
				st = "queued"
			case errCompactActive:
				st = "running"
			default:
				st = "unknown"
			}
			keep(err.Error())
			return
		}
		switch st {
		case "done", "failed", StateClosed:
		default:
			keep("state is " + st)
			return
		}
		endedAt := c.result.End
		if st == StateClosed && c.result.ClosedAt.After(endedAt) {
			endedAt = c.result.ClosedAt
		}
		if endedAt.IsZero() {
			keep("missing end timestamp")
			return
		}
		if opts.Now.Sub(endedAt) < opts.OlderThan {
			keep("newer than compact_after")
			return
		}
		bytes := size(ctx, wt, 200000)
		mode := compactHygiene
		if opts.DryRun {
			mode = compactPreview
		}
		if err := compactWorkspace(ctx, dir, c, mode); err != nil {
			keep(err.Error())
			return
		}
		action := "compacted"
		if opts.DryRun {
			action = "would_compact"
		}
		rep.Compacted = append(rep.Compacted, name)
		rep.Actions = append(rep.Actions, CompactAction{Name: name, State: st, Action: action, BytesFreed: bytes})
		rep.BytesFreed += bytes
	})
	return rep, err
}

// os.Root confines estimates even if a directory is replaced during the scan.
func dirSizeBounded(ctx context.Context, root string, maxEntries int) int64 {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return 0
	}
	tree, err := os.OpenRoot(root)
	if err != nil {
		return 0
	}
	defer tree.Close()
	var total int64
	var walk func(string, int)
	walk = func(dir string, depth int) {
		if depth > 64 || ctx.Err() != nil || maxEntries <= 0 {
			return
		}
		f, err := tree.Open(dir)
		if err != nil {
			return
		}
		defer f.Close()
		for maxEntries > 0 && ctx.Err() == nil {
			entries, err := f.ReadDir(min(128, maxEntries))
			if err != nil {
				return
			}
			maxEntries -= len(entries)
			for _, e := range entries {
				if ctx.Err() != nil {
					return
				}
				info, err := e.Info()
				if err != nil {
					continue
				}
				if info.IsDir() {
					walk(filepath.Join(dir, e.Name()), depth+1)
				} else if info.Mode().IsRegular() {
					total += info.Size()
				}
			}
		}
	}
	walk(".", 0)
	return total
}
