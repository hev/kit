package foh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
)

func slashResult(t *testing.T, m *TUI, cmd tea.Cmd) {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected asynchronous slash command")
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		msg = batch[0]()
	}
	if _, ok := msg.(hevSlashDoneMsg); !ok {
		t.Fatalf("expected completion, got %T", msg)
	}
	m.Update(msg)
}

func TestHevSlashRunsWithoutAgentAndRecordsBoundedContext(t *testing.T) {
	provider := &scripted{}
	m, a := newTestTUI(t, provider)
	m.opts.HevCommands = []HevSlashCommand{
		{Name: "cluster", DefaultArgs: []string{"ls"}, TakesArg: true},
		{Name: "board", DefaultArgs: []string{"list"}, TakesArg: true},
	}
	var calls []hevCall
	out := "oven down\n" + strings.Repeat("界\n", 2000)
	a.Tools.Hev = fakeHev(&calls, out, nil)
	cmd := submit(m, "/cluster")
	if len(calls) != 0 || len(a.History()) != 0 || m.busy {
		t.Fatal("slash command ran synchronously or started an agent turn")
	}
	if len(m.entries) != 1 || m.entries[0].kind != entryCard || !m.entries[0].running {
		t.Fatalf("expected running card: %+v", m.entries)
	}
	if !strings.Contains(plain(m), "running…") {
		t.Fatal("running card missing from transcript")
	}
	slashResult(t, m, cmd)
	if m.entries[0].running || m.entries[0].card.Summary != "oven down" ||
		!strings.Contains(plain(m), "● hev cluster ls · oven down") || strings.Contains(plain(m), "界") {
		t.Fatalf("completed card failed to summarize output: %s", plain(m))
	}
	m.Update(key(tea.KeyCtrlO))
	if !strings.Contains(plain(m), "界") {
		t.Fatal("expanded card missing output")
	}
	history := a.History()
	if len(history) != 1 || len(history[0].Content) > 4096 || !utf8.ValidString(history[0].Content) ||
		!strings.Contains(history[0].Content, "hev cluster ls (terminal result):\noven down") ||
		!strings.HasSuffix(history[0].Content, "(truncated)") {
		t.Fatal("oversized slash result did not produce bounded UTF-8 context")
	}
	slashResult(t, m, submit(m, `/board search "swim failover" 'a b' c\ d "" '$(literal)'`))
	if len(calls) != 2 || !slices.Equal(calls[0].args, []string{"cluster", "ls"}) ||
		!slices.Equal(calls[1].args, []string{"board", "search", "swim failover", "a b", "c d", "", "$(literal)"}) {
		t.Fatalf("runner argv = %+v", calls)
	}
	if cmd := submit(m, `/board search "unfinished`); cmd != nil || len(calls) != 2 ||
		!strings.Contains(plain(m), "unfinished quote or escape") {
		t.Fatal("malformed quoting should give an error and refuse execution")
	}
}

func TestHevSlashSecretsGuard(t *testing.T) {
	m, a := newTestTUI(t, &scripted{})
	m.opts.HevCommands = []HevSlashCommand{{Name: "secrets", Mode: HevSlashGuarded}}
	var calls []hevCall
	const secret = "test-private-value"
	a.Tools.AddSecret(secret)
	a.Tools.Hev = fakeHev(&calls, "daemon up\n"+secret, nil)
	for _, allowed := range []string{"status --json", "ping", "doctor", "--help", "-h"} {
		slashResult(t, m, submit(m, "/secrets "+allowed))
		e := m.entries[len(m.entries)-1]
		if !e.card.OK || !strings.Contains(e.card.Body, "daemon up") ||
			strings.Contains(e.card.Body, secret) || len(a.History()) != 0 {
			t.Fatal("allowed diagnostic was lost, leaked a known secret or entered history")
		}
	}
	if len(calls) != 5 {
		t.Fatalf("allowed diagnostics made %d runner calls", len(calls))
	}
	for _, refused := range []string{"", "read " + secret, "env " + secret, "run " + secret, "unknown",
		"--help --help=false read " + secret, "-h read " + secret, `"unfinished`} {
		if cmd := submit(m, "/secrets "+refused); cmd != nil {
			t.Fatalf("unsafe form invoked runner: %q", refused)
		}
		e := m.entries[len(m.entries)-1]
		if e.kind != entryError || e.text != secretsSlashError || len(a.History()) != 0 || len(calls) != 5 {
			t.Fatal("unsafe form was echoed, invoked the runner or entered history")
		}
	}
	a.Tools.Hev = fakeHev(&calls, secret, errors.New(secret))
	slashResult(t, m, submit(m, "/secrets status"))
	e := m.entries[len(m.entries)-1]
	if e.card.OK || strings.Contains(e.card.Body, secret) || len(a.History()) != 0 {
		t.Fatal("diagnostic failure leaked its raw output or error")
	}
}

func TestHevSlashReviewUsesTerminalHandoff(t *testing.T) {
	m, a := newTestTUI(t, &scripted{})
	m.opts.HevCommands = []HevSlashCommand{{Name: "review", Mode: HevSlashTerminal, TakesArg: true}}
	a.Tools.Hev = func(context.Context, []string, string) ([]byte, error) {
		t.Fatal("/review used the background runner")
		return nil, nil
	}
	cmd := submit(m, "/review example")
	if cmd == nil {
		t.Fatal("/review did not schedule a terminal handoff")
	}
	// Bubble Tea's exec message is private. Compare its type with the message
	// produced by ExecProcess without starting any terminal subprocess.
	got, want := cmd(), tea.ExecProcess(nil, nil)()
	if reflect.TypeOf(got) != reflect.TypeOf(want) || m.hevRunning != 0 {
		t.Fatalf("review returned %T, want %T", got, want)
	}
}

func TestHevSlashPaletteAndNativePrecedence(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	for _, native := range slashCommands {
		m.opts.HevCommands = append(m.opts.HevCommands, HevSlashCommand{
			Name: strings.TrimPrefix(native.Name, "/"), Group: "cluster", Summary: "shadow",
		})
	}
	m.opts.HevCommands = append(m.opts.HevCommands, HevSlashCommand{Name: "version"})
	for i := 0; i < 22; i++ {
		m.opts.HevCommands = append(m.opts.HevCommands, HevSlashCommand{
			Name: fmt.Sprintf("cluster-%02d", i), Group: "cluster", TakesArg: true,
		})
	}
	typeText(m, "/")
	matches := m.matchingCommands()
	if len(matches) != len(slashCommands)+23 || !slices.Equal(matches[:len(slashCommands)], slashCommands) ||
		matches[len(slashCommands)].Group != "Cluster:" || matches[len(matches)-1].Group != "Other:" {
		t.Fatalf("palette order or deduplication wrong: %+v", matches)
	}
	for i := range matches {
		rows := strings.Split(m.renderCommandSuggestions(100), "\n")
		if len(rows) != 9 || !strings.Contains(rows[8], fmt.Sprintf("… %d more · type to filter", len(matches)-8)) {
			t.Fatalf("at cursor %d, palette rows = %v", i, rows)
		}
		if !slices.ContainsFunc(rows[:8], func(row string) bool {
			return strings.HasPrefix(strings.TrimSpace(row), "› "+matches[i].Name+" ") || strings.TrimSpace(row) == "› "+matches[i].Name
		}) {
			t.Fatalf("selection %s missing at cursor %d: %v", matches[i].Name, i, rows)
		}
		if i == 10 {
			m.Update(key(tea.KeyUp))
			if m.cmdStart != 3 {
				t.Fatalf("window jumped on upward movement: %d", m.cmdStart)
			}
			m.Update(key(tea.KeyDown))
		}
		if i < len(matches)-1 {
			m.Update(key(tea.KeyDown))
		}
	}
	m.Update(key(tea.KeyTab))
	if m.input.Value() != "/version" {
		t.Fatalf("no-arg completion = %q", m.input.Value())
	}
	m.input.Reset()
	typeText(m, "/cluster-00")
	m.Update(key(tea.KeyTab))
	if m.input.Value() != "/cluster-00 " {
		t.Fatalf("arg completion = %q", m.input.Value())
	}
	m.input.Reset()
	if cmd := submit(m, "/help"); cmd != nil || m.entries[len(m.entries)-1].detail != helpText {
		t.Fatal("Cobra shadowed native /help")
	}

}

func TestLabelSlashPostsOnlyLabelForActiveTurn(t *testing.T) {
	key := "hev_" + strings.Repeat("A", 32)
	secret := "fixture-secret-value"
	requests := make(chan map[string]any, 5)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/labels" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("unexpected gateway request")
		}
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		requests <- payload
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	m, agent := newTestTUI(t, NewClient(server.URL, key))
	agent.Session = &SessionLog{ID: "fixture-session"}
	agent.Tools.AddSecret(secret)
	agent.nextTurn()
	for _, tc := range []struct {
		command string
		fields  string
	}{
		{"/bad lost  context", `"verdict":"bad","ideal_note":"lost  context"`},
		{"/baddog " + key + " " + secret, `"verdict":"bad","ideal_note":"[REDACTED] [REDACTED]"`},
		{"/good", `"verdict":"gold"`},
		{"/gooddog kept the context", `"verdict":"gold","ideal_note":"kept the context"`},
		{"/pin password='two words' keep the rest", `"pinned_eval":true,"eval_rule":"password=[REDACTED] keep the rest"`},
	} {
		cmd := submit(m, tc.command)
		if cmd == nil {
			t.Fatalf("label command did not schedule a save: %q", tc.fields)
		}
		m.Update(cmd())
		var want map[string]any
		if err := json.Unmarshal([]byte(`{"session_id":"fixture-session","turn":1,`+tc.fields+"}"), &want); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-requests:
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("payload = %v, want %v", got, want)
			}
		default:
			t.Fatal("label did not reach the gateway")
		}
	}
	for _, command := range []string{"/bad", "/baddog  ", "/pin   "} {
		if cmd := submit(m, command); cmd != nil || !strings.HasPrefix(m.entries[len(m.entries)-1].text, "usage: ") {
			t.Fatalf("%q should show usage without scheduling work", command)
		}
	}
	if len(requests) != 0 || len(agent.history) != 0 || agent.turn != 1 || m.busy {
		t.Fatal("labeling sent a model turn or changed model history")
	}
	if view := plain(m); strings.Contains(view, key) || strings.Contains(view, secret) || !strings.Contains(view, "session fixture-session turn 1") {
		t.Fatal("missing or unsafe label confirmation")
	}
}

func TestLabelSlashFallbackKeepsScrubbedRecordsAndRefusesLegacyKeys(t *testing.T) {
	key := "hev_" + strings.Repeat("B", 32)
	legacy := "hk_" + strings.Repeat("C", 24)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("invalid credential reached label endpoint")
		}
		http.Error(w, "server echoed "+key, http.StatusBadGateway)
	}))
	defer server.Close()
	m, agent := newTestTUI(t, nil)
	agent.Session = &SessionLog{ID: "offline-session"}
	for _, provider := range []Provider{NewClient(server.URL, key), NewClient(server.URL, legacy), nil} {
		agent.Provider = provider
		cmd := submit(m, "/good retry after token=secret-value "+legacy)
		m.Update(cmd())
		got := m.entries[len(m.entries)-1].text
		if !strings.Contains(got, "saved locally") || strings.Contains(got, key) || strings.Contains(got, legacy) || strings.Contains(got, "secret-value") {
			t.Fatal("missing or unsafe fallback confirmation")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".hev", "labels", "labels.jsonl")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"session_id\":\"offline-session\",\"turn\":0,\"verdict\":\"gold\",\"ideal_note\":\"retry after token=[REDACTED] [REDACTED]\"}\n"
	if string(b) != strings.Repeat(want, 3) {
		t.Fatal("local records were missing, malformed, or unsafe")
	}
	t.Setenv("HOME", path)
	t.Setenv("USERPROFILE", path)
	cmd := submit(m, "/good "+key)
	m.Update(cmd())
	if got := m.entries[len(m.entries)-1].text; got != "could not save label; retry the command" {
		t.Fatal("local write failure must show a generic error")
	}
}
