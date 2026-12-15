package hygiene

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
)

var traceNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func traceFixture(t *testing.T, home, name string, age time.Duration) string {
	t.Helper()
	p := filepath.Join(home, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("trace\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := traceNow.Add(-age)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return p
}
func traceSig(t *testing.T, p string) string {
	t.Helper()
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%d-%d", info.Size(), info.ModTime().UnixNano())
}
func writeTraceProof(t *testing.T, home string, units map[string]string) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"units": units})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(home, ".hev", "index-state.json")
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
}
func requireTraceExists(t *testing.T, p string, want bool) {
	t.Helper()
	_, err := os.Lstat(p)
	if (err == nil) != want {
		t.Fatalf("exists(%s) = %v; want %t", p, err, want)
	}
}

func TestTraceAgeConfiguration(t *testing.T) {
	for _, value := range []string{"", "24h", "7d", "14d", "30d", "336h"} {
		cfg := Config{PruneTracesAfter: value}
		if err := cfg.Validate(); err != nil {
			t.Errorf("%q: %v", value, err)
		}
	}
	for _, value := range []string{"23h59m", "0d", "-1d", "0", "secret", "999999999999999d", "4294967295d"} {
		cfg := Config{PruneTracesAfter: value}
		if err := cfg.Validate(); err == nil {
			t.Errorf("accepted %q", value)
		} else if strings.Contains(err.Error(), value) {
			t.Errorf("error exposes config value %q", value)
		}
	}
	cfg := DefaultConfig()
	if cfg.PruneTraces || cfg.PruneTracesAfterDuration() != 336*time.Hour {
		t.Fatal(cfg)
	}
	cfg.PruneTracesAfter = "7d"
	if err := cfg.Validate(); err != nil || cfg.PruneTracesAfterDuration() != 168*time.Hour {
		t.Fatal(cfg, err)
	}
	home := t.TempDir()
	p := filepath.Join(home, "config.toml")
	if err := os.WriteFile(p, []byte("[hygiene]\nprune_traces = true\nprune_traces_after = '14d'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(p)
	if err != nil || !loaded.PruneTraces || loaded.PruneTracesAfterDuration() != 336*time.Hour {
		t.Fatal(loaded, err)
	}
}

func TestTraceHarnessesAndIngestionGate(t *testing.T) {
	for _, harness := range []string{".claude/projects", ".codex/sessions", ".pi/agent/sessions", ".dot/traces"} {
		t.Run(harness, func(t *testing.T) {
			home := t.TempDir()
			units := map[string]string{}
			for _, name := range []string{"bare", "prefixed", "missing", "size", "mtime", "recent", "boundary"} {
				age := 400 * time.Hour
				if name == "recent" {
					age = time.Hour
				}
				if name == "boundary" {
					age = 336 * time.Hour
				}
				p := traceFixture(t, home, harness+"/2026/01/01/"+name+".jsonl", age)
				sig := traceSig(t, p)
				switch name {
				case "missing":
					continue
				case "size":
					sig = "999-" + strings.Split(sig, "-")[1]
				case "mtime":
					sig = strings.Split(sig, "-")[0] + "-1"
				case "prefixed":
					p = strings.Repeat("a", 64) + ":" + p
				}
				units[p] = sig
			}
			sqlite := traceFixture(t, home, harness+"/state.sqlite", 400*time.Hour)
			units[sqlite] = traceSig(t, sqlite)
			writeTraceProof(t, home, units)
			before, err := os.ReadFile(filepath.Join(home, ".hev/index-state.json"))
			if err != nil {
				t.Fatal(err)
			}
			rep := pruneTraces(context.Background(), home, 336*time.Hour, traceNow, false)
			if rep.Pruned != 2 || rep.BytesFreed != 12 || rep.Kept["not_ingested"] != 1 || rep.Kept["modified_since_ingest"] != 2 || rep.Kept["too_recent"] != 2 {
				t.Fatalf("%+v", rep)
			}
			requireTraceExists(t, sqlite, true)
			for _, name := range []string{"bare", "prefixed"} {
				requireTraceExists(t, filepath.Join(home, harness, "2026/01/01", name+".jsonl"), false)
			}
			after, _ := os.ReadFile(filepath.Join(home, ".hev/index-state.json"))
			if string(before) != string(after) {
				t.Fatal("changed index state")
			}
			b, _ := json.Marshal(rep)
			if strings.Contains(string(b), home) || !strings.Contains(string(b), "~/") {
				t.Fatalf("unsanitized report %s", b)
			}
		})
	}
}

func TestTraceAbsentCorruptUnreadableProof(t *testing.T) {
	for _, kind := range []string{"missing", "corrupt", "unreadable", "null", "invalid_unit"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			p := traceFixture(t, home, ".codex/sessions/session.jsonl", 400*time.Hour)
			state := filepath.Join(home, ".hev/index-state.json")
			if err := os.MkdirAll(filepath.Dir(state), 0700); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "corrupt":
				if err := os.WriteFile(state, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			case "unreadable":
				if err := os.Mkdir(state, 0700); err != nil {
					t.Fatal(err)
				}
			case "null":
				if err := os.WriteFile(state, []byte("null"), 0600); err != nil {
					t.Fatal(err)
				}
			case "invalid_unit":
				if err := os.WriteFile(state, []byte(`{"units":{"secret":2}}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			rep := pruneTraces(context.Background(), home, 336*time.Hour, traceNow, false)
			if rep.Pruned != 0 || rep.Kept["not_ingested"] != 1 {
				t.Fatal(rep)
			}
			requireTraceExists(t, p, true)
		})
	}
}

func TestTraceSymlinksAndCodexExclusions(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	target := traceFixture(t, outside, "secret.jsonl", 400*time.Hour)
	root := filepath.Join(home, ".codex/sessions")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	for name, dest := range map[string]string{"link.jsonl": target, "linked-dir": outside} {
		if err := os.Symlink(dest, filepath.Join(root, name)); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	units := map[string]string{target: traceSig(t, target)}
	for _, name := range []string{"state.sqlite", "state.sqlite-wal", "state.sqlite-shm", "state.sqlite.jsonl"} {
		p := traceFixture(t, home, ".codex/sessions/"+name, 400*time.Hour)
		units[p] = traceSig(t, p)
	}
	outsideSession := traceFixture(t, home, ".codex/outside.jsonl", 400*time.Hour)
	units[outsideSession] = traceSig(t, outsideSession)
	units[filepath.Join(root, "link.jsonl")] = traceSig(t, target)
	units[filepath.Join(root, "linked-dir/secret.jsonl")] = traceSig(t, target)
	writeTraceProof(t, home, units)
	rep := pruneTraces(context.Background(), home, 336*time.Hour, traceNow, false)
	if rep.Pruned != 0 || rep.Kept["unsafe_path"] != 2 || rep.Kept["excluded"] != 4 {
		t.Fatal(rep)
	}
	requireTraceExists(t, target, true)
	requireTraceExists(t, outsideSession, true)
	// Also refuse a symlink in an ancestor of the harness root.
	if err := os.MkdirAll(filepath.Join(outside, "projects"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	rep = pruneTraces(context.Background(), home, 336*time.Hour, traceNow, false)
	if rep.Kept["unsafe_root"] != 1 {
		t.Fatal(rep)
	}
}

func TestTraceEmptyDirectoriesAndHardFloor(t *testing.T) {
	home := t.TempDir()
	p := traceFixture(t, home, ".codex/sessions/2020/01/01/old.jsonl", 400*time.Hour)
	recent := traceFixture(t, home, ".dot/traces/recent.jsonl", 23*time.Hour)
	writeTraceProof(t, home, map[string]string{p: traceSig(t, p), recent: traceSig(t, recent)})
	rep := pruneTraces(context.Background(), home, time.Hour, traceNow, false)
	if rep.Pruned != 1 || rep.Kept["too_recent"] != 1 {
		t.Fatal(rep)
	}
	requireTraceExists(t, filepath.Join(home, ".codex/sessions/2020"), false)
	requireTraceExists(t, filepath.Join(home, ".codex/sessions"), true)
}

func TestAgyTraceConversationAndEphemeralLogs(t *testing.T) {
	for _, kind := range []string{"ingested", "native", "metadata", "missing", "modified", "recent_attachment", "recent_pb", "symlink", "no_transcript", "both_primary_ingested", "both_primary_missing", "both_primary_modified", "fallback_ingested", "fallback_missing", "recent_companion"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			base := ".gemini/antigravity-cli/"
			brain := base + "brain/id/"
			transcript := traceFixture(t, home, brain+".system_generated/logs/transcript_full.jsonl", 400*time.Hour)
			attachment := traceFixture(t, home, brain+"artifact.txt", 400*time.Hour)
			pb := traceFixture(t, home, base+"conversations/id.pb", 400*time.Hour)
			task := traceFixture(t, home, brain+".system_generated/tasks/task-old.log", 400*time.Hour)
			cli := traceFixture(t, home, base+"log/cli-old.log", 400*time.Hour)
			recentCli := traceFixture(t, home, base+"log/cli-new.log", time.Hour)
			otherLog := traceFixture(t, home, base+"log/other.log", 400*time.Hour)
			units := map[string]string{transcript: traceSig(t, transcript)}
			want := 5
			switch kind {
			case "native", "metadata":
				units[transcript] = strings.ReplaceAll(units[transcript], "-", ":")
				if kind == "metadata" {
					units[transcript] += ":abcdef123456"
				}
			case "missing":
				units = nil
				want = 2
			case "modified":
				units[transcript] = "1-1"
				want = 2
			case "recent_attachment":
				if err := os.Chtimes(attachment, traceNow, traceNow); err != nil {
					t.Fatal(err)
				}
				want = 2
			case "recent_pb":
				if err := os.Chtimes(pb, traceNow, traceNow); err != nil {
					t.Fatal(err)
				}
				want = 2
			case "symlink":
				if err := os.Symlink(t.TempDir(), filepath.Join(home, brain, "linked")); err != nil {
					t.Skip(err)
				}
				want = 2
			case "no_transcript":
				if err := os.Remove(transcript); err != nil {
					t.Fatal(err)
				}
				want = 2
			case "both_primary_ingested", "both_primary_missing", "both_primary_modified", "recent_companion":
				companion := traceFixture(t, home, brain+".system_generated/logs/transcript.jsonl", 400*time.Hour)
				want = 6
				if kind == "both_primary_missing" || kind == "both_primary_modified" {
					units = map[string]string{companion: traceSig(t, companion)}
					if kind == "both_primary_modified" {
						units[transcript] = "1-1"
					}
					want = 2
				}
				if kind == "recent_companion" {
					if err := os.Chtimes(companion, traceNow, traceNow); err != nil {
						t.Fatal(err)
					}
					want = 2
				}
			case "fallback_ingested", "fallback_missing":
				if err := os.Remove(transcript); err != nil {
					t.Fatal(err)
				}
				fallback := traceFixture(t, home, brain+".system_generated/logs/transcript.jsonl", 400*time.Hour)
				units = map[string]string{fallback: traceSig(t, fallback)}
				if kind == "fallback_missing" {
					units = nil
					want = 2
				}
			}
			writeTraceProof(t, home, units)
			dry := pruneTraces(context.Background(), home, 336*time.Hour, traceNow, true)
			requireTraceExists(t, task, true)
			requireTraceExists(t, cli, true)
			real := pruneTraces(context.Background(), home, 336*time.Hour, traceNow, false)
			if dry.Pruned != want || real.Pruned != want || real.BytesFreed != int64(want*6) || !reflect.DeepEqual(dry, real) {
				t.Fatalf("dry=%+v real=%+v want=%d", dry, real, want)
			}
			requireTraceExists(t, recentCli, true)
			requireTraceExists(t, otherLog, true)
			requireTraceExists(t, attachment, want == 2)
			requireTraceExists(t, pb, want == 2)
			requireTraceExists(t, filepath.Join(home, brain), want == 2)
			requireTraceExists(t, filepath.Join(home, base, "brain"), true)
		})
	}
}

func traceTree(t *testing.T, home string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		contents := ""
		if info.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			contents = string(b)
		}
		out[p] = fmt.Sprintf("%s:%d:%d:%s", info.Mode(), info.Size(), info.ModTime().UnixNano(), contents)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTraceRunnerOptInDryRunAndState(t *testing.T) {
	home := t.TempDir()
	tmp := t.TempDir()
	p := traceFixture(t, home, ".claude/projects/project/session.jsonl", 400*time.Hour)
	writeTraceProof(t, home, map[string]string{p: traceSig(t, p)})
	cfg := DefaultConfig()
	zero := 0
	cfg.MinFreeGB = &zero
	r := Runner{Home: home, TempDir: tmp, DispatchDir: tmp, OS: "linux", Now: func() time.Time { return traceNow }, DiskFree: func(string) (uint64, error) { return 100 << 30, nil }, CompactRuns: func(dispatch.CompactOptions) (dispatch.CompactReport, error) { return dispatch.CompactReport{}, nil }}
	before := traceTree(t, home)
	rep, err := r.Run(context.Background(), cfg, true)
	if err != nil || rep.Traces.Enabled || rep.Traces.Kept != nil || rep.Traces.Samples != nil {
		t.Fatal(rep, err)
	}
	if !reflect.DeepEqual(before, traceTree(t, home)) {
		t.Fatal("disabled run changed files")
	}
	cfg.PruneTraces = true
	dry, err := r.Run(context.Background(), cfg, true)
	if err != nil || dry.Traces.Pruned != 1 || dry.Traces.BytesFreed != 6 {
		t.Fatal(dry, err)
	}
	if !reflect.DeepEqual(before, traceTree(t, home)) {
		t.Fatal("dry-run modified files or metadata")
	}
	requireTraceExists(t, StatePath(home), false)
	real, err := r.Run(context.Background(), cfg, false)
	if err != nil || real.Traces.Pruned != 1 {
		t.Fatal(real, err)
	}
	state, err := readState(home)
	if err != nil || state.Traces.Pruned != real.Traces.Pruned || state.Traces.BytesFreed != real.Traces.BytesFreed || !reflect.DeepEqual(state.Traces.Samples, real.Traces.Samples) {
		t.Fatal(state, err)
	}
	requireTraceExists(t, p, false)
}

func TestAgyKeepsEmptyUnprovenConversation(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".gemini/antigravity-cli/brain/empty")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	rep := pruneTraces(context.Background(), home, 336*time.Hour, traceNow, false)
	if rep.Pruned != 0 {
		t.Fatal(rep)
	}
	requireTraceExists(t, dir, true)
}

func TestTraceChangedAfterInventory(t *testing.T) {
	home := t.TempDir()
	name := "session.jsonl"
	file := traceFixture(t, home, name, 400*time.Hour)
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	rep := TraceReport{Kept: map[string]int{}}
	p := tracePruner{ctx: context.Background(), root: root, report: &rep}
	if err := os.WriteFile(file, []byte("updated"), 0600); err != nil {
		t.Fatal(err)
	}
	p.remove(traceFile{name, info})
	if rep.Pruned != 0 || rep.Kept["changed_during_scan"] != 1 {
		t.Fatal(rep)
	}
	requireTraceExists(t, file, true)
}

func TestAgyDetectsNewConversationFile(t *testing.T) {
	home := t.TempDir()
	file := traceFixture(t, home, "brain/id/transcript.jsonl", 400*time.Hour)
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	p := tracePruner{ctx: context.Background(), root: root}
	inventory := map[string]traceFile{"brain/id/transcript.jsonl": {"brain/id/transcript.jsonl", info}}
	if !p.sameConversation("brain/id", inventory) {
		t.Fatal("unchanged conversation refused")
	}
	traceFixture(t, home, "brain/id/new.txt", time.Hour)
	if p.sameConversation("brain/id", inventory) {
		t.Fatal("new file not detected")
	}
}

func TestTraceSymlinkedHomeProof(t *testing.T) {
	for _, canonicalKey := range []bool{false, true} {
		t.Run(fmt.Sprintf("canonical_key=%t", canonicalKey), func(t *testing.T) {
			realHome := t.TempDir()
			home := filepath.Join(t.TempDir(), "home")
			if err := os.Symlink(realHome, home); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			file := traceFixture(t, home, ".codex/sessions/old.jsonl", 400*time.Hour)
			key := file
			if canonicalKey {
				var err error
				key, err = filepath.EvalSymlinks(file)
				if err != nil {
					t.Fatal(err)
				}
			}
			target := traceFixture(t, t.TempDir(), "outside.jsonl", 400*time.Hour)
			link := filepath.Join(home, ".codex/sessions/link.jsonl")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			writeTraceProof(t, home, map[string]string{key: traceSig(t, file), link: traceSig(t, target)})
			rep := pruneTraces(context.Background(), home, 336*time.Hour, traceNow, false)
			if rep.Pruned != 1 || rep.Kept["unsafe_path"] != 1 {
				t.Fatal(rep)
			}
			requireTraceExists(t, file, false)
			requireTraceExists(t, link, true)
			requireTraceExists(t, target, true)
		})
	}
}
