//go:build !windows

package compat

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/peers/nativeinbox"
	"github.com/hev/kit/internal/testenv"
)

// Rule: `peers send HOST/NAME` to a host with a [peers.hosts] endpoint goes
// through hevd and never runs ssh, whether hevd delivers, refuses or hangs;
// a wedged hevd fails within its bound. Kept: a host without an endpoint
// still uses ssh.
func TestSendUsesConfiguredHEVDWithoutSSH(t *testing.T) {
	_ = os.Unsetenv("TMUX")
	_ = os.Unsetenv("TMUX_PANE")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	for _, k := range []string{"PEERS_REMOTE_FROM", "PEERS_FROM", "PEERS_HOSTS", "HEV_PEERS_BACKEND"} {
		t.Setenv(k, "")
	}
	t.Setenv("PEERS_SELF", "fixture")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", os.Getenv("PATH"))
	store := nativeinbox.AtHome(home)
	me, err := store.Register(home, "sender", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close(me) })
	t.Setenv("HEV_NATIVE_PEER", me.Name)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	sshMarker := filepath.Join(home, "ssh-called")
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\n: > '"+sshMarker+"'\ncat >/dev/null\necho 'sent to desk [id x]'\n"), 0700)
	os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\nexit 1\n"), 0700)

	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/peers/enqueue" || r.Header.Get("Authorization") != "Bearer tok-0123456789abcdefghijklmnopqrstuv" {
			http.Error(w, "unauthorized", 401)
			return
		}
		var q map[string]any
		json.NewDecoder(r.Body).Decode(&q)
		got = append(got, q)
		json.NewEncoder(w).Encode(map[string]string{"status": "delivered to session inbox", "detail": "desk"})
	}))
	defer srv.Close()
	config := filepath.Join(home, "config.toml")
	write := func(url string) {
		os.WriteFile(config, []byte("[peers.hosts.buildbox]\nurl = \""+url+"\"\ntoken = \"tok-0123456789abcdefghijklmnopqrstuv\"\n"), 0600)
	}
	t.Setenv("HEV_CONFIG", config)
	send := func(target string) (int, string) {
		var out, errOut bytes.Buffer
		code := Main([]string{"send", target, "hello", "--id", "msg-1"}, strings.NewReader(""), &out, &errOut, nil)
		return code, out.String() + errOut.String()
	}
	sshRan := func() bool { _, err := os.Stat(sshMarker); return err == nil }

	write(srv.URL)
	if code, out := send("buildbox/desk"); code != 0 || !strings.Contains(out, "via hevd: delivered to session inbox") {
		t.Fatal(code, out)
	}
	if len(got) != 1 || got[0]["target"] != "desk" || got[0]["message"] != "hello" || got[0]["from"] != "fixture/"+me.Name || got[0]["id"] != "msg-1" {
		t.Fatalf("%+v", got)
	}
	defer testenv.ShortHEVDBounds(t)()
	for _, url := range []string{"http://" + testenv.Blackhole(t), "http://127.0.0.1:1"} {
		write(url)
		start := time.Now()
		if code, out := send("buildbox/desk"); code == 0 || !strings.Contains(out, "not falling back to ssh") {
			t.Fatal(url, code, out)
		}
		if took := time.Since(start); took > 3*time.Second {
			t.Fatalf("%s took %v", url, took)
		}
	}
	if sshRan() {
		t.Fatal("ssh ran for a configured hevd host")
	}
	if len(got) != 1 {
		t.Fatal("hevd send retried", len(got))
	}
	if code, out := send("otherbox/desk"); code != 0 || !sshRan() {
		t.Fatal("host without an endpoint did not use ssh", code, out)
	}
}

// Rule (peer inventory): `peers ls --everywhere --json` asks endpoint hosts
// through hevd with zero ssh calls, queries hosts in parallel, and a
// wedged host is reported within its bound without hiding healthy hosts.
// Kept: a host with no endpoint still answers over ssh.
func TestLsEverywhereUsesHEVDInventoryInParallel(t *testing.T) {
	_ = os.Unsetenv("TMUX")
	_ = os.Unsetenv("TMUX_PANE")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	for _, k := range []string{"PEERS_REMOTE_FROM", "PEERS_FROM", "HEV_PEERS_BACKEND"} {
		t.Setenv(k, "")
	}
	t.Setenv("PEERS_SELF", "fixture")
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, "bin")
	os.MkdirAll(bin, 0700)
	sshLog := filepath.Join(home, "ssh-hosts")
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nfor a; do last=$a; done\nfor a; do case $a in -*|BatchMode*|Connect*|Server*) ;; *) echo \"$a\" >> '"+sshLog+"'; break;; esac; done\nprintf '{\"version\":1,\"host\":\"\",\"at\":1,\"panes\":[]}'\n"), 0700)
	os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\nexit 1\n"), 0700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var labels []string
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q map[string]any
		json.NewDecoder(r.Body).Decode(&q)
		labels = append(labels, q["label"].(string))
		if r.URL.Path != "/v1/peers/inventory" || r.Header.Get("Authorization") != "Bearer tok-0123456789abcdefghijklmnopqrstuv" {
			http.Error(w, "no", 401)
			return
		}
		w.Write([]byte(`{"version":1,"host":"good","at":2,"panes":[{"address":"good/desk"}]}`))
	}))
	defer healthy.Close()
	config := filepath.Join(home, "config.toml")
	os.WriteFile(config, []byte("[peers.hosts.good]\nurl = \""+healthy.URL+"\"\ntoken = \"tok-0123456789abcdefghijklmnopqrstuv\"\n"+
		"[peers.hosts.wedged]\nurl = \"http://"+testenv.Blackhole(t)+"\"\ntoken = \"tok-0123456789abcdefghijklmnopqrstuv\"\n"+
		"[peers.hosts.wedged2]\nurl = \"http://"+testenv.Blackhole(t)+"\"\ntoken = \"tok-0123456789abcdefghijklmnopqrstuv\"\n"), 0600)
	t.Setenv("HEV_CONFIG", config)
	t.Setenv("PEERS_HOSTS", "good wedged wedged2 sshbox")
	defer testenv.ShortHEVDBounds(t)()
	start := time.Now()
	var out, errOut bytes.Buffer
	if code := Main([]string{"ls", "--everywhere", "--json"}, strings.NewReader(""), &out, &errOut, nil); code != 0 {
		t.Fatal(code, errOut.String())
	}
	// Two wedged hosts in parallel cost one bound, not two.
	if took := time.Since(start); took > 2500*time.Millisecond {
		t.Fatalf("inventory took %v; hosts were not bounded in parallel", took)
	}
	var doc struct {
		Hosts []struct {
			Host, Source, Error string
			Panes               []map[string]any
			ElapsedMS           *int64 `json:"elapsed_ms"`
		}
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err, out.String())
	}
	got := map[string]string{}
	for _, h := range doc.Hosts {
		got[h.Host] = h.Source + "|" + h.Error
		if h.ElapsedMS == nil {
			t.Fatal("no elapsed time for", h.Host)
		}
		if h.Host == "good" && (h.Error != "" || len(h.Panes) != 1) {
			t.Fatalf("healthy host lost: %+v", h)
		}
	}
	if got["good"] != "hevd|" || !strings.HasPrefix(got["wedged"], "hevd|") || got["wedged"] == "hevd|" || got["sshbox"] != "ssh|" {
		t.Fatalf("%v", got)
	}
	b, _ := os.ReadFile(sshLog)
	if strings.TrimSpace(string(b)) != "sshbox" {
		t.Fatalf("ssh calls: %q", b)
	}
	if len(labels) != 1 || labels[0] != "good" {
		t.Fatal(labels)
	}
}
