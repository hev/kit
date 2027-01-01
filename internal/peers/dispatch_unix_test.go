//go:build !windows

package peers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/peers/compat"
	"github.com/hev/kit/internal/testenv"
)

func TestDispatchPeerStableAcrossRealRework(t *testing.T) {
	e, _ := fixture(t)
	t.Setenv("PEERS_TEST_SUPERVISOR", "1")
	dir := filepath.Join(dispatch.Root(), "example")
	os.MkdirAll(filepath.Join(dir, "wt"), 0700)
	dispatch.WriteJSON(filepath.Join(dir, "meta.json"), dispatch.Meta{Order: dispatch.Order{Name: "example", Harness: "codex"}, Branch: "d/example"})
	os.WriteFile(filepath.Join(dir, "order.md"), []byte("order"), 0600)
	ps, err := e.list(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	before, err := find(ps, "local/example")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := e.Run(context.Background(), []string{"send", "local/example", "ended result", "--from", "local/desk"}, strings.NewReader(""), &out, io.Discard); err != nil || !strings.Contains(out.String(), "held") {
		t.Fatal(out.String(), err)
	}
	if _, err := dispatch.Handle(dispatch.Request{Action: "rework", Name: "example", Note: "another round", Cap: 1}); err != nil {
		t.Fatal(err)
	}
	ps, err = e.list(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	after, err := find(ps, "local/example")
	if err != nil {
		t.Fatal(err)
	}
	if before.Address != "local/d-example" || before.Address != after.Address || before.Identity != after.Identity {
		t.Fatal("run address changed", before, after)
	}
	archives, _ := filepath.Glob(filepath.Join(dir, "inbox.md.*"))
	if len(archives) != 1 {
		t.Fatal("held run message lost during rework", archives)
	}
	b, _ := os.ReadFile(archives[0])
	if !strings.Contains(string(b), "ended result") {
		t.Fatal(string(b))
	}
	b, _ = json.Marshal(after)
	if !bytes.Contains(b, []byte(`"run":true`)) {
		t.Fatal(string(b))
	}
}

// Handle launches the current executable on rework. Only the explicit fixture
// may enter the bounded substitute supervisor.
func TestMain(m *testing.M) {
	if os.Getenv("PEERS_TEST_CLI") == "1" && len(os.Args) > 1 && os.Args[1] == compat.NativeCommand {
		os.Exit(compat.Main(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, nil))
	}
	if len(os.Args) > 1 && os.Args[1] == "dispatch" {
		if os.Getenv("PEERS_TEST_SUPERVISOR") != "1" || strings.Join(os.Args[1:], " ") != "dispatch supervise -- example" {
			os.Exit(2)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(dispatch.Root(), "example", "supervisor.json")); err == nil {
				os.Exit(0)
			}
		}
		os.Exit(1)
	}
	testenv.IsolateLayer()
	os.Exit(m.Run())
}
