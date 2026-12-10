package dispatch

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The test binary is a portable scorer subprocess, including on Windows.
func TestClimbMetricHelper(t *testing.T) {
	if os.Getenv("CLIMB_SCALE_HELPER") != "1" {
		return
	}
	if os.Getenv("GH_TOKEN") != "" {
		os.Exit(42)
	}
	switch os.Getenv("CLIMB_SCALE_RESULT") {
	case "bad":
		os.Stdout.WriteString("secret-value /private/metric/path")
		os.Exit(1)
	case "missing":
		os.Stdout.WriteString(`{"score":1}`)
	default:
		os.Stdout.WriteString(`{"score":12,"errors":0,"ram_headroom_mb":100,"disk_headroom_mb":200}`)
	}
	os.Exit(0)
}
func TestClimbEvaluateProtectsBeforeScoringAndKeepsNeighbor(t *testing.T) {
	for _, protected := range []bool{true, false} {
		t.Run(map[bool]string{true: "protected", false: "neighbor"}[protected], func(t *testing.T) {
			swarmHome(t)
			repo := filepath.Join(Root(), "ascent-g1-c1", "wt")
			if e := os.MkdirAll(repo, 0700); e != nil {
				t.Fatal(e)
			}
			git := func(args ...string) string {
				t.Helper()
				out, e := climbCommand(context.Background(), repo, append([]string{"git"}, args...)...)
				if e != nil {
					t.Fatal(args, e)
				}
				return strings.TrimSpace(out)
			}
			git("init")
			git("config", "user.name", "Test")
			git("config", "user.email", "test@example.invalid")
			for _, p := range []string{"fixture.txt", "neighbor.txt"} {
				if e := os.WriteFile(filepath.Join(repo, p), []byte("base"), 0600); e != nil {
					t.Fatal(e)
				}
			}
			git("add", ".")
			git("commit", "-m", "base")
			base := git("rev-parse", "HEAD")
			file := "neighbor.txt"
			if protected {
				file = "fixture.txt"
			}
			if e := os.WriteFile(filepath.Join(repo, file), []byte("changed"), 0600); e != nil {
				t.Fatal(e)
			}
			git("add", ".")
			git("commit", "-m", "candidate")
			head := git("rev-parse", "HEAD")
			// A local bare origin exercises pushed-head verification without network.
			origin := filepath.Join(t.TempDir(), "origin.git")
			git("init", "--bare", origin)
			git("remote", "add", "origin", origin)
			git("push", "origin", "HEAD:refs/heads/d/ascent-g1-c1")
			exe, e := os.Executable()
			if e != nil {
				t.Fatal(e)
			}
			s, e := ParseClimb(climbExample)
			if e != nil {
				t.Fatal(e)
			}
			s.Protect = []string{"fixture.txt"}
			s.Metric.Command = []string{exe, "-test.run=^TestClimbMetricHelper$"}
			s.Rungs = []ClimbRung{{Name: "small", Env: map[string]string{"CLIMB_SCALE_HELPER": "1"}}}
			t.Setenv("GH_TOKEN", "must-not-inherit")
			candidate := ClimbCandidate{Run: "ascent-g1-c1", ParentHead: base, ProtectedBase: base, Head: head}
			m, dq, e := (localClimbOps{}).Evaluate(context.Background(), s, candidate)
			if e != nil || dq != protected {
				t.Fatalf("dq=%v error=%v", dq, e)
			}
			if !protected && m.Score != 12 {
				t.Fatal(m)
			}
			if !protected {
				for _, mode := range []string{"bad", "missing"} {
					s.Rungs[0].Env["CLIMB_SCALE_RESULT"] = mode
					_, _, err := (localClimbOps{}).Evaluate(context.Background(), s, candidate)
					if err == nil {
						t.Fatal("bad metric accepted")
					}
					if strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), "/private/") {
						t.Fatal(err)
					}
				}
			}
			if out, e := exec.Command("git", "-C", repo, "status", "--porcelain").Output(); e != nil || len(out) != 0 {
				t.Fatal("scorer altered candidate checkout")
			}
		})
	}
}
