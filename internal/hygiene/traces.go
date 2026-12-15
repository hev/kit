package hygiene

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// TraceReport counts files, including conversation attachments and ephemeral logs.
// Samples are bounded and relative to the user's home; file contents never enter reports.
type TraceReport struct {
	Enabled    bool           `json:"enabled"`
	After      string         `json:"after"`
	Pruned     int            `json:"pruned"`
	BytesFreed int64          `json:"bytes_freed"`
	Kept       map[string]int `json:"kept,omitempty"`
	Samples    []TraceAction  `json:"samples,omitempty"`
}

type TraceAction struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type traceFile struct {
	name string
	info fs.FileInfo
}

type tracePruner struct {
	ctx    context.Context
	root   *os.Root
	prefix string
	cutoff time.Time
	proof  map[string][]string
	dry    bool
	report *TraceReport
}

func (p *tracePruner) record(name, reason string) {
	if reason != "pruned" {
		p.report.Kept[reason]++
	}
	if len(p.report.Samples) < 20 {
		p.report.Samples = append(p.report.Samples, TraceAction{Path: "~/" + filepath.ToSlash(filepath.Join(p.prefix, name)), Reason: reason})
	}
}

// safeTracePath rejects every symlink component, even links pointing inside the root.
// Root additionally confines filesystem operations if a component changes concurrently.
func safeTracePath(root *os.Root, name string) bool {
	parts := strings.Split(filepath.ToSlash(name), "/")
	current := ""
	for _, part := range parts {
		current = path.Join(current, part)
		info, err := root.Lstat(filepath.FromSlash(current))
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

func traceProof(home string) map[string][]string {
	var state struct {
		Units map[string]string `json:"units"`
	}
	b, err := os.ReadFile(filepath.Join(home, ".hev", "index-state.json"))
	if err != nil || json.Unmarshal(b, &state) != nil {
		return nil
	}
	out := map[string][]string{}
	for key, sig := range state.Units {
		// Historical target-prefixed keys use a hex target hash followed by ':'.
		if !filepath.IsAbs(key) {
			prefix, rest, ok := strings.Cut(key, ":")
			if !ok || len(prefix) != 64 || strings.Trim(prefix, "0123456789abcdefABCDEF") != "" || !filepath.IsAbs(rest) {
				continue
			}
			key = rest
		}
		if filepath.Clean(key) != key {
			continue
		}
		out[key] = append(out[key], sig)
	}
	return out
}

func (p *tracePruner) eligible(f traceFile, ingested, agy bool) string {
	if p.ctx.Err() != nil {
		return "cancelled"
	}
	if !safeTracePath(p.root, f.name) {
		return "unsafe_path"
	}
	if !f.info.Mode().IsRegular() {
		return "unsupported_type"
	}
	if !f.info.ModTime().Before(p.cutoff) {
		return "too_recent"
	}
	if !ingested {
		return ""
	}
	sigs := p.proof[filepath.Join(p.root.Name(), f.name)]
	if len(sigs) == 0 {
		return "not_ingested"
	}
	exact := fmt.Sprintf("%d-%d", f.info.Size(), f.info.ModTime().UnixNano())
	native := fmt.Sprintf("%d:%d", f.info.Size(), f.info.ModTime().UnixNano())
	for _, sig := range sigs {
		if sig == exact || (agy && (sig == native || strings.HasPrefix(sig, native+":"))) {
			return ""
		}
	}
	return "modified_since_ingest"
}

func (p *tracePruner) unchanged(f traceFile) bool {
	if !safeTracePath(p.root, f.name) {
		return false
	}
	current, err := p.root.Lstat(f.name)
	return err == nil && os.SameFile(f.info, current) && current.Size() == f.info.Size() && current.ModTime().Equal(f.info.ModTime()) && current.Mode().IsRegular()
}

func (p *tracePruner) remove(f traceFile) {
	if p.ctx.Err() != nil {
		p.record(f.name, "cancelled")
		return
	}
	if !p.unchanged(f) {
		p.record(f.name, "changed_during_scan")
		return
	}
	if !p.dry {
		if err := p.root.Remove(f.name); err != nil {
			p.record(f.name, "remove_error")
			return
		}
	}
	p.report.Pruned++
	p.report.BytesFreed += f.info.Size()
	p.record(f.name, "pruned")
}

// pruneTraces is called only after the opt-in check, so a disabled pass does no
// trace or ingestion-state I/O. No code here writes the daemon's index state.
func pruneTraces(ctx context.Context, home string, age time.Duration, now time.Time, dry bool) TraceReport {
	report := TraceReport{Enabled: true, Kept: map[string]int{}}
	if age < 24*time.Hour {
		age = 24 * time.Hour
	}
	canonicalHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		report.Kept["home_unavailable"]++
		return report
	}
	homeRoot, err := os.OpenRoot(canonicalHome)
	if err != nil {
		report.Kept["home_unavailable"]++
		return report
	}
	defer homeRoot.Close()
	proof := traceProof(canonicalHome)
	// hevd may record the lexical Home prefix (for example /var on macOS).
	// Normalize only that prefix; never resolve symlinks inside a harness root.
	if alias := filepath.Clean(home); filepath.IsAbs(alias) && alias != canonicalHome {
		for name, sigs := range proof {
			if rel, ok := strings.CutPrefix(name, alias+string(filepath.Separator)); ok {
				canonical := filepath.Join(canonicalHome, rel)
				proof[canonical] = append(proof[canonical], sigs...)
			}
		}
	}
	for _, prefix := range []string{".claude/projects", ".codex/sessions", ".pi/agent/sessions", ".dot/traces", ".gemini/antigravity-cli"} {
		if _, err := homeRoot.Lstat(filepath.FromSlash(prefix)); os.IsNotExist(err) {
			continue
		}
		if !safeTracePath(homeRoot, prefix) {
			report.Kept["unsafe_root"]++
			continue
		}
		root, err := homeRoot.OpenRoot(filepath.FromSlash(prefix))
		if err != nil {
			report.Kept["root_unavailable"]++
			continue
		}
		p := tracePruner{ctx: ctx, root: root, prefix: prefix, cutoff: now.Add(-age), proof: proof, dry: dry, report: &report}
		if prefix == ".gemini/antigravity-cli" {
			p.agy()
		} else {
			p.jsonl()
		}
		root.Close()
	}
	return report
}

func (p *tracePruner) jsonl() {
	var dirs []string
	_ = fs.WalkDir(p.root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if p.ctx.Err() != nil {
			return p.ctx.Err()
		}
		if err != nil {
			p.record(name, "read_error")
			return nil
		}
		if d.IsDir() {
			if name != "." {
				dirs = append(dirs, name)
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			p.record(name, "unsafe_path")
			return nil
		}
		if !strings.HasSuffix(name, ".jsonl") || (p.prefix == ".codex/sessions" && strings.Contains(path.Base(name), ".sqlite")) {
			p.record(name, "excluded")
			return nil
		}
		info, err := d.Info()
		if err != nil {
			p.record(name, "read_error")
			return nil
		}
		f := traceFile{name, info}
		if reason := p.eligible(f, true, false); reason != "" {
			p.record(name, reason)
		} else {
			p.remove(f)
		}
		return nil
	})
	p.emptyDirs(dirs)
}

func (p *tracePruner) emptyDirs(dirs []string) {
	if p.dry || p.ctx.Err() != nil {
		return
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if safeTracePath(p.root, dirs[i]) {
			_ = p.root.Remove(dirs[i])
		} // Remove refuses nonempty directories.
	}
}

func agyEphemeral(name string) bool {
	dir, base := path.Split(name)
	return (dir == "log/" && strings.HasPrefix(base, "cli-") && strings.HasSuffix(base, ".log")) ||
		(strings.HasPrefix(name, "brain/") && len(strings.Split(name, "/")) == 5 && strings.HasSuffix(dir, "/.system_generated/tasks/") && strings.HasPrefix(base, "task-") && strings.HasSuffix(base, ".log"))
}

func (p *tracePruner) agy() {
	// Inventory before making any changes: recent attachments block conversation
	// deletion, and dry-run sees the same inventory as a real run.
	files := map[string]traceFile{}
	scanFailed := false
	var dirs []string
	_ = fs.WalkDir(p.root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if p.ctx.Err() != nil {
			return p.ctx.Err()
		}
		if err != nil {
			scanFailed = true
			p.record(name, "read_error")
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, name)
			return nil
		}
		info, err := d.Info()
		if err != nil {
			scanFailed = true
			p.record(name, "read_error")
			return nil
		}
		files[name] = traceFile{name, info}
		return nil
	})
	if scanFailed || p.ctx.Err() != nil {
		return
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	handled := map[string]bool{}
	disposable := map[string]bool{}
	// Enumerate direct brain children, never synthesize IDs from arbitrary paths.
	entries, err := fs.ReadDir(p.root.FS(), "brain")
	if err != nil && !os.IsNotExist(err) {
		p.record("brain", "read_error")
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		base := "brain/" + entry.Name() + "/"
		var group []traceFile
		// Match trace.AgySource.Units: full wins whenever present, even if
		// its proof is missing or stale. The companion still needs age/safety checks.
		primary := base + ".system_generated/logs/transcript_full.jsonl"
		if _, ok := files[primary]; !ok {
			primary = base + ".system_generated/logs/transcript.jsonl"
		}
		reason := ""
		for _, name := range names {
			f := files[name]
			if !strings.HasPrefix(name, base) {
				continue
			}
			group = append(group, f)
			if r := p.eligible(f, name == primary, true); r != "" {
				reason = r
			}
		}
		if _, ok := files[primary]; !ok {
			reason = "not_ingested"
		}
		pb := "conversations/" + entry.Name() + ".pb"
		if f, ok := files[pb]; ok {
			// Keep both sides when a recent or unsafe protobuf suggests activity.
			group = append(group, f)
			if r := p.eligible(f, false, true); r != "" {
				reason = r
			}
		}
		// Detect new files as well as updates before deleting any conversation files.
		if reason == "" && !p.sameConversation(strings.TrimSuffix(base, "/"), files) {
			reason = "changed_during_scan"
		}
		// Recheck the complete group before the first deletion.
		if reason == "" {
			for _, f := range group {
				if !p.unchanged(f) {
					reason = "changed_during_scan"
					break
				}
			}
		}
		if reason == "" {
			disposable[strings.TrimSuffix(base, "/")] = true
		}
		for _, f := range group {
			if reason == "" {
				p.remove(f)
				handled[f.name] = true
			} else if !agyEphemeral(f.name) {
				p.record(f.name, reason)
				handled[f.name] = true
			}
		}
	}
	for _, name := range names {
		f := files[name]
		if handled[name] {
			continue
		}
		if !agyEphemeral(name) {
			p.record(name, "excluded")
			continue
		}
		if reason := p.eligible(f, false, true); reason != "" {
			p.record(name, reason)
		} else {
			p.remove(f)
		}
	}
	// Only conversation directories are disposable; keep shared logs/tasks roots.
	var conversationDirs []string
	for _, dir := range dirs {
		parts := strings.Split(dir, "/")
		if len(parts) >= 2 && disposable[strings.Join(parts[:2], "/")] {
			conversationDirs = append(conversationDirs, dir)
		}
	}
	p.emptyDirs(conversationDirs)
}

// sameConversation refuses a newly created file or an unreadable subtree. Removal
// remains per-file (never RemoveAll), so later arrivals cannot be swept up.
func (p *tracePruner) sameConversation(base string, inventory map[string]traceFile) bool {
	unchanged := true
	err := fs.WalkDir(p.root.FS(), base, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p.ctx.Err() != nil {
			return p.ctx.Err()
		}
		if d.IsDir() {
			return nil
		}
		f, found := inventory[name]
		if !found || !p.unchanged(f) {
			unchanged = false
			return fs.SkipAll
		}
		return nil
	})
	return err == nil && unchanged
}
