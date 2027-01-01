package main

import (
	"bytes"
	"github.com/hev/kit/internal/layerwire"
	"github.com/hev/kit/internal/layerwire/journaltest"
	"github.com/hev/kit/internal/peers"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/testenv"
)

func TestPinnedPeersArgs(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		want string
		ok   bool
	}{
		{[]string{"/x/peers", "ls"}, "ls", true},
		{[]string{"peers.exe"}, "", true},
		{[]string{"/x/peers-inbox-hook"}, "inbox-hook", true},
		{[]string{"peers-runtime", "claude", "-m"}, "runtime claude -m", true},
		{[]string{"/x/hev", "peers-native", "inbox", "ack", "a"}, "inbox ack a", true},
		{[]string{"/x/hev", "peers", "ls"}, "", false},
		{[]string{"/x/hev"}, "", false},
	} {
		args, ok := pinnedPeersArgs(tc.argv)
		if ok != tc.ok || strings.Join(args, " ") != tc.want {
			t.Errorf("%v: got %q %v", tc.argv, args, ok)
		}
	}
}

func TestPinnedPeersIgnoresBackend(t *testing.T) {
	t.Setenv("HEV_PEERS_BACKEND", "peers")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMUX_TMPDIR", testenv.SocketDir(t))
	t.Setenv("TMUX_PANE", "")
	c := newPeersCommand(true)
	var out, errout bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&errout)
	// The reference-compatible CLI rejects the limit itself, without executing the override.
	c.SetArgs([]string{"inbox", "--session", "desk", "--peek", "--limit", "0"})
	err := c.Execute()
	if exit, ok := err.(*commandExit); !ok || exit.code != 1 || !strings.Contains(errout.String(), "peers: --limit must be 1..64") {
		t.Fatalf("%v: %s", err, errout.String())
	}
}

func TestPeersInboxOnlyUsesNativeEngine(t *testing.T) {
	if !nativePeersEngine([]string{"send", "x", "y", "--inbox-only"}) {
		t.Fatal("--inbox-only must select the native engine")
	}
	t.Setenv("HEV_PEERS_ENGINE", "native")
	if !nativePeersEngine([]string{"ls"}) {
		t.Fatal("HEV_PEERS_ENGINE=native must select the native engine")
	}
	t.Setenv("HEV_PEERS_ENGINE", "")
	if nativePeersEngine([]string{"send", "x", "y"}) {
		t.Fatal("plain sends use the reference-compatible CLI")
	}
}

func TestLayerLeadingFromSend(t *testing.T) {
	journaltest.Start(t)
	t.Setenv("PEERS_SELF", "local")
	j := layerwire.PeerJournal()
	snapshot := map[string]any{"host": "mini", "at": float64(time.Now().UnixMilli()) / 1000, "panes": []peers.Peer{{Session: "desk", Address: "mini/desk", Identity: "one", Inbox: true}}}
	d, err := layerwire.NewDocument("presence", "mini", "inventory", "latest", snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := j.UpsertLatest(d); err != nil {
		t.Fatal(err)
	}
	c := newPeersCommand(false)
	c.SetArgs([]string{"--from", "foo", "send", "mini/desk", "hi"})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	rows, err := j.Documents("peer", "mini", "")
	if err != nil || len(rows) != 1 || !strings.Contains(rows[0].Payload, "foo") || !strings.Contains(rows[0].Payload, "hi") {
		t.Fatal(rows, err)
	}
}
