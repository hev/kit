//go:build !windows

package peers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/testenv"
)

func TestHEVDRunInboxLiveAndEnded(t *testing.T) {
	e, _ := fixture(t)
	dir := filepath.Join(dispatch.Root(), "example")
	os.MkdirAll(filepath.Join(dir, "wt"), 0700)
	dispatch.WriteJSON(filepath.Join(dir, "meta.json"), dispatch.Meta{Order: dispatch.Order{Name: "example"}})
	testenv.LiveSupervisor(t, dir)
	for i, live := range []bool{true, true, false} {
		want := "held for ended run"
		if live {
			want = "delivered to run inbox"
		}
		if i == 1 {
			want = "queued for next round"
			dispatch.WriteJSON(filepath.Join(dir, "schedule.json"), dispatch.Schedule{Rounds: 1, Next: time.Date(2026, 1, 1, 12, 34, 0, 0, time.UTC)})
		}
		if !live {
			if err := os.Remove(filepath.Join(dir, "supervisor.json")); err != nil {
				t.Fatal(err)
			}
		}
		b, _ := json.Marshal(enqueue{Target: "example", From: "remote/sender", Message: want})
		req := httptest.NewRequest("POST", "/v1/peers/enqueue", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer secret")
		w := httptest.NewRecorder()
		e.Handler("secret").ServeHTTP(w, req)
		var d delivery
		json.Unmarshal(w.Body.Bytes(), &d)
		if i == 1 && !strings.Contains(d.Detail, "queued for next round at 12:34") {
			t.Fatal(d)
		}
		if w.Code != 200 || d.Status != want {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "inbox.md"))
	if err != nil || !strings.Contains(string(b), "delivered to run inbox") || !strings.Contains(string(b), "held for ended run") {
		t.Fatal(string(b), err)
	}
}

// Rule: with a hevd endpoint configured, neither a refused nor a blackholed
// endpoint runs ssh, and a blackholed one fails within its bound.
func TestHEVDConfiguredNeverRunsSSH(t *testing.T) {
	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-called")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\n: > '"+marker+"'\ncat >/dev/null\nprintf '{\"log\":\"\"}\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := closed.Addr().String()
	closed.Close()
	blackhole := testenv.Blackhole(t)
	defer testenv.ShortHEVDBounds(t)()
	for _, addr := range []string{refused, blackhole} {
		tr := HEVDTransport{Hosts: map[string]Endpoint{"remote": {URL: "http://" + addr, Token: "secret"}}, Fallback: SSHTransport{}}
		start := time.Now()
		err = tr.Execute(context.Background(), "remote", []string{"send", "desk", "body", "--from", "local/sender"}, strings.NewReader(""), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "not falling back to ssh") {
			t.Fatal(addr, err)
		}
		if took := time.Since(start); took > 3*time.Second {
			t.Fatalf("hevd send to %s took %v, past its bound", addr, took)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("ssh ran for a configured hevd endpoint")
	}
	// Kept: a host with no endpoint still uses the explicit SSH path.
	tr := HEVDTransport{Hosts: map[string]Endpoint{}, Fallback: SSHTransport{Quiet: true}}
	if err := tr.Execute(context.Background(), "remote", []string{"send", "desk", "body", "--from", "local/sender"}, strings.NewReader(""), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("host without an endpoint did not use ssh")
	}
}
