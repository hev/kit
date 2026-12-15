//go:build !windows

package peers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/internal/peers/compat"
	"github.com/hev/kit/internal/testenv"
	"github.com/hev/kit/internal/workspace"
)

func TestCloseDryRunProtectionAndHEVDHandoff(t *testing.T) {
	for _, binary := range []string{"tmux", "bash"} {
		if _, err := exec.LookPath(binary); err != nil {
			t.Skipf("%s is required", binary)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("HEV_CONFIG", filepath.Join(home, ".hev", "config.toml"))
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("PEERS_SELF", "macbook")
	t.Setenv("CLOSE_TEST_TOKEN", testListener)

	e := New()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Every tmux invocation uses this test's private directory and socket.
	socket := filepath.Join(testenv.SocketDir(t), "socket")
	e.Command = func(ctx context.Context, name string, in io.Reader, args ...string) (string, error) {
		if name == "tmux" {
			args = append([]string{"-S", socket, "-f", "/dev/null"}, args...)
		}
		return command(ctx, name, in, args...)
	}
	tm := func(args ...string) string {
		t.Helper()
		out, err := e.tmux(ctx, args...)
		if err != nil {
			t.Fatalf("tmux %v: %v", args, err)
		}
		return strings.TrimSpace(out)
	}
	machinery := []string{"job-build", "factory-cook", "x-worker-y", "x-gaffer-y", "x-foreman-y"}
	for _, name := range append(append([]string{}, machinery...), "plain") {
		name := name
		id := tm("new-session", "-d", "-s", name, "-P", "-F", "#{session_id}", "sleep 45")
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = e.tmux(cleanup, "kill-session", "-t", id)
		})
	}
	// Start the pane command only after the test's listener credential is
	// known, so the screen exercises both credential and path redaction.
	fohID := tm("new-session", "-d", "-s", "foh-kit", "-P", "-F", "#{session_id}", "bash -c 'printf \"lines for handoff\\n%s /home/operator/private/file\\n\" \"$CLOSE_TEST_TOKEN\"; exec -a claude sleep 45'")
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = e.tmux(cleanup, "kill-session", "-t", fohID)
	})
	tm("set-option", "-t", fohID, "@peers-role", "foh")
	pid := tm("display-message", "-p", "-t", fohID, "#{pane_pid}")
	idDir := filepath.Join(home, ".claude", "sessions")
	if err := os.MkdirAll(idDir, 0700); err != nil {
		t.Fatal(err)
	}
	const transcriptID = "12345678-1234-4234-8234-123456789abc"
	if err := os.WriteFile(filepath.Join(idDir, pid+".json"), []byte(`{"sessionId":"`+transcriptID+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	plainID := tm("display-message", "-p", "-t", "=plain:", "#{session_id}")
	t.Setenv("TMUX_PANE", tm("display-message", "-p", "-t", fohID, "#{pane_id}"))
	ready := time.Now().Add(3 * time.Second)
	for {
		panes, err := e.listPanes(ctx, false, map[string]bool{"foh-kit": true})
		if err == nil && len(panes) == 1 && panes[0].Agent == "claude" {
			break
		}
		if time.Now().After(ready) {
			t.Fatalf("test agent did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A session outside the client's directory stays visible only to that
	// client. Invalid options must never produce additional inventory rows.
	scope := compat.Scope{Enabled: true, Workspaces: map[string]workspace.Workspace{"hev": {}, "client": {}}}
	for _, tag := range []string{"client", "unknown", " client", "hev\nclient\x1f", ""} {
		tm("set-option", "-t", plainID, "@session-workspace", tag)
		for _, selected := range []string{"client", "hev"} {
			scope.Workspace.Name = selected
			want := tag == selected || tag == "" && selected == "hev"
			_, err := e.Close(ctx, []string{plainID}, true, scope)
			if (err == nil) != want {
				t.Fatalf("close tag %q in %s: %v", tag, selected, err)
			}
			e.Scope = scope
			rows, err := e.list(ctx, true)
			if err != nil {
				t.Fatal(err)
			}
			seen := false
			for _, p := range rows {
				if p.Session == "plain" {
					seen = true
				}
			}
			if seen != want {
				t.Fatalf("native listing tag %q in %s: visible %t", tag, selected, seen)
			}
		}
	}
	e.Scope = compat.Scope{}

	for _, invalid := range append(append([]string{}, machinery...), "", "foh", "host/foh-kit", "$99999") {
		if _, err := e.Close(ctx, []string{"plain", invalid}, false, compat.Scope{}); err == nil {
			t.Fatalf("accepted unsafe or non-exact target %q", invalid)
		}
		tm("has-session", "-t", plainID)
	}
	for _, name := range machinery {
		tm("display-message", "-p", "-t", "="+name+":", "#{session_id}")
	}

	var reads, writes atomic.Int32
	notes := make(chan dispatch.Request, 4)
	oldRead, oldWrite := dispatchRPCRunner, dispatchOwnerRunner
	t.Cleanup(func() { dispatchRPCRunner, dispatchOwnerRunner = oldRead, oldWrite })
	dispatchRPCRunner = func(_ context.Context, q dispatch.Request) dispatch.Response {
		reads.Add(1)
		if q.Action != "orchestrator-owners" {
			t.Errorf("unexpected read: %s", q.Action)
		}
		rows := []dispatch.Row{}
		for _, entry := range [][]string{
			{"o-qualified", "Adams-MacBook-Air.local/foh-kit"},
			{"o-bare", "foh-kit"},
			{"o-other-host", "other/foh-kit"},
			{"o-plain", "plain"},
			{"o-qualified", "Adams-MacBook-Air.local/foh-kit"},
		} {
			rows = append(rows, dispatch.Row{Kind: "orch", State: "idle", Meta: dispatch.Meta{Order: dispatch.Order{Name: entry[0], Reply: entry[1]}}})
		}
		return dispatch.Response{Rows: rows}
	}
	dispatchOwnerRunner = func(_ context.Context, q dispatch.Request) dispatch.Response {
		writes.Add(1)
		notes <- q
		return dispatch.Response{}
	}

	owner, err := hevdnet.IssueOwnerKey("", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	live := httptest.NewServer(e.Handler(testListener))
	defer live.Close()
	readOnly := httptest.NewServer(e.Handler(testListener))
	defer readOnly.Close()
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	for label, ep := range map[string]hevdnet.Endpoint{
		"oven":    {URL: live.URL, Token: testListener, Owner: owner},
		"macbook": {URL: live.URL, Token: testListener},
		"offline": {URL: dead.URL, Token: testListener, Owner: owner},
		"no-key":  {URL: readOnly.URL, Token: testListener},
	} {
		if _, err := hevdnet.SetHost("", label, ep); err != nil {
			t.Fatal(err)
		}
	}

	dry, err := e.Close(ctx, []string{"foh-kit", plainID, fohID}, true, compat.Scope{})
	if err != nil || len(dry.Sessions) != 2 || dry.Sessions[1].ID != fohID || len(dry.Sessions[1].Notices) != 4 ||
		dry.Sessions[1].Status != "planned" || writes.Load() != 0 || reads.Load() != 3 || len(dry.Warnings) != 1 {
		t.Fatalf("dry run: %+v, err=%v reads=%d writes=%d", dry, err, reads.Load(), writes.Load())
	}
	tm("has-session", "-t", fohID)
	tm("has-session", "-t", plainID)

	// Deliberately refuse the first kill. A fresh close of the same tmux
	// incarnation must reuse the delivery keys after the handoffs succeeded.
	run := e.Command
	var kills []string
	e.Command = func(ctx context.Context, name string, in io.Reader, args ...string) (string, error) {
		if name == "tmux" && args[0] == "kill-session" {
			kills = append(kills, args[2])
			if len(kills) <= 2 {
				return "", errors.New("test kill refusal")
			}
		}
		return run(ctx, name, in, args...)
	}
	if _, err := e.Close(ctx, []string{fohID, "plain"}, false, compat.Scope{}); err == nil {
		t.Fatal("kill refusal was lost")
	}
	result, err := e.Close(ctx, []string{fohID, "plain"}, false, compat.Scope{})
	if err != nil || len(result.Warnings) != 3 || writes.Load() != 2 || len(kills) != 4 ||
		kills[0] != plainID || kills[1] != fohID || kills[2] != plainID || kills[3] != fohID {
		t.Fatalf("close: %+v, err=%v, writes=%d, kills=%v", result, err, writes.Load(), kills)
	}
	for _, notice := range result.Sessions[1].Notices {
		if notice.Host == "no-key" && notice.Status != "unconfirmed" {
			t.Errorf("handoff without an owner key was reported as %s", notice.Status)
		}
	}
	close(notes)
	for q := range notes {
		if q.Action != "say" || !strings.Contains(q.Note, "checkpoint.md") ||
			!strings.Contains(q.Note, "lines for handoff") || !strings.Contains(q.Note, transcriptID) || strings.Contains(q.Note, "/home/operator/private/file") ||
			strings.Contains(q.Note, testListener) || strings.Contains(q.Note, owner) {
			t.Errorf("handoff context or redaction was lost for %s", q.Name)
		}
	}
	for _, id := range []string{plainID, fohID} {
		if _, err := e.tmux(ctx, "has-session", "-t", id); err == nil {
			t.Errorf("session %s survived close", id)
		}
	}
}
