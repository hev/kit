package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
)

// A fake key in the shape HideKitKeys removes; never a real credential.
const fakeLeakKey = "sk-fixture0123456789abcdefLEAK"

func lsFixture() map[string]dispatch.Response {
	row := func(kind, name, state string) dispatch.Row {
		return dispatch.Row{Kind: kind, Meta: dispatch.Meta{Order: dispatch.Order{Name: name}, Start: time.Now()}, State: state, Trace: "TRACEID-" + name}
	}
	failed := row("run", "Kit-Fix-Login", "failed")
	failed.Error = strings.Repeat("very long error text ", 20)
	return map[string]dispatch.Response{
		"oven": {Rows: []dispatch.Row{
			row("run", "kit-cli-filters", "running"),
			row("run", "kit-docs", "queued"),
			row("run", "lyr-sync", "needs-review"),
			row("run", "kit-merged", "done"),
			row("run", "kit-stuck", "blocked"),
			failed,
			row("orch", "o-train", "waiting"),
			row("orch", "o-finished", "complete"),
		}},
	}
}

func runDispatchView(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newDispatchCommand()
	var out, errout bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errout)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func lsHome(t *testing.T) {
	t.Helper()
	adoptHome(t, "[hosts.oven]\nssh = 'oven'\n")
	old := dispatchInventory
	t.Cleanup(func() { dispatchInventory = old })
	dispatchInventory = func(dispatch.Config, string, *dispatch.ListFilter) map[string]dispatch.Response { return lsFixture() }
}

// listedNames is the first column of each table row after the header.
func listedNames(out string) []string {
	var names []string
	for i, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		names = append(names, strings.Fields(line)[0])
	}
	return names
}

func sameNames(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	seen := map[string]bool{}
	for _, g := range got {
		seen[g] = true
	}
	for _, w := range want {
		if !seen[w] {
			return false
		}
	}
	return true
}

// Rule: --match keeps exactly the rows whose name contains the text, any
// case, and drops every other row; it composes with --all and --json.
func TestDispatchLsMatch(t *testing.T) {
	lsHome(t)
	out, err := runDispatchView(t, "ls", "--match", "KIT")
	if err != nil {
		t.Fatal(err)
	}
	// Default visibility still applies: done and failed kit runs stay hidden.
	if got := listedNames(out); !sameNames(got, "kit-cli-filters", "kit-docs", "kit-stuck") {
		t.Fatalf("--match KIT listed %v\n%s", got, out)
	}
	out, err = runDispatchView(t, "ls", "--match", "kit", "--all")
	if err != nil {
		t.Fatal(err)
	}
	if got := listedNames(out); !sameNames(got, "kit-cli-filters", "kit-docs", "kit-stuck", "kit-merged", "Kit-Fix-Login") {
		t.Fatalf("--match kit --all listed %v", got)
	}
	out, err = runDispatchView(t, "ls", "--match", "lyr", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var inv map[string]dispatch.Response
	if err := json.Unmarshal([]byte(out), &inv); err != nil {
		t.Fatal(err, out)
	}
	if rows := inv["oven"].Rows; len(rows) != 1 || rows[0].Name != "lyr-sync" {
		t.Fatalf("--json --match lyr: %+v", rows)
	}
	out, err = runDispatchView(t, "ls", "--match", "nothing-matches")
	if err != nil || len(listedNames(out)) != 0 {
		t.Fatalf("%v %q", err, out)
	}
}

// Rule: --state keeps rows in the listed states (completed ones included)
// and only those; --active is the open states. Unknown or empty states, and
// --active with --state, are refused before any host is asked.
func TestDispatchLsStateAndActive(t *testing.T) {
	lsHome(t)
	out, err := runDispatchView(t, "ls", "--state", "done,Blocked")
	if err != nil {
		t.Fatal(err)
	}
	if got := listedNames(out); !sameNames(got, "kit-merged", "kit-stuck") {
		t.Fatalf("--state done,blocked listed %v", got)
	}
	out, err = runDispatchView(t, "ls", "--active")
	if err != nil {
		t.Fatal(err)
	}
	if got := listedNames(out); !sameNames(got, "kit-cli-filters", "kit-docs", "lyr-sync", "kit-stuck", "o-train") {
		t.Fatalf("--active listed %v", got)
	}
	out, err = runDispatchView(t, "ls", "--active", "--match", "kit")
	if err != nil {
		t.Fatal(err)
	}
	if got := listedNames(out); !sameNames(got, "kit-cli-filters", "kit-docs", "kit-stuck") {
		t.Fatalf("--active --match kit listed %v", got)
	}

	asked := false
	dispatchInventory = func(dispatch.Config, string, *dispatch.ListFilter) map[string]dispatch.Response {
		asked = true
		return lsFixture()
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"ls", "--state", "runing"}, `unknown state "runing"`},
		{[]string{"ls", "--state", "running,,done"}, "empty state"},
		{[]string{"ls", "--state", ""}, "empty state"},
		{[]string{"ls", "--active", "--state", "running"}, "mutually exclusive"},
	} {
		_, err := runDispatchView(t, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if tc.want != "mutually exclusive" && !strings.Contains(err.Error(), "needs-review") {
			t.Fatalf("%v: error does not name the valid states: %v", tc.args, err)
		}
	}
	if asked {
		t.Fatal("a refused filter still asked the hosts")
	}
}

// Rule: --compact drops TRACE, ROUNDS, LAST, NEXT and STEER and caps ERROR;
// the default table keeps every column.
func TestDispatchLsCompact(t *testing.T) {
	lsHome(t)
	full, err := runDispatchView(t, "ls", "--all")
	if err != nil {
		t.Fatal(err)
	}
	header := strings.SplitN(full, "\n", 2)[0]
	for _, col := range []string{"TRACE", "ROUNDS", "LAST", "NEXT", "STEER", "ERROR"} {
		if !strings.Contains(header, col) {
			t.Fatalf("default header lost %s: %s", col, header)
		}
	}
	if !strings.Contains(full, "TRACEID-kit-docs") || !strings.Contains(full, strings.Repeat("very long error text ", 10)) {
		t.Fatal("default table lost the trace or the full error")
	}
	out, err := runDispatchView(t, "ls", "--all", "--compact")
	if err != nil {
		t.Fatal(err)
	}
	header = strings.SplitN(out, "\n", 2)[0]
	for _, col := range []string{"TRACE", "ROUNDS", "LAST", "NEXT", "STEER"} {
		if strings.Contains(header, col) {
			t.Fatalf("--compact kept %s: %s", col, header)
		}
	}
	for _, col := range []string{"NAME", "HOST", "STATE", "PR", "ERROR"} {
		if !strings.Contains(header, col) {
			t.Fatalf("--compact lost %s: %s", col, header)
		}
	}
	if strings.Contains(out, "TRACEID-") {
		t.Fatal("--compact printed a trace id")
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "Kit-Fix-Login") {
			if !strings.Contains(line, "…") || strings.Contains(line, strings.Repeat("very long error text ", 4)) {
				t.Fatalf("--compact did not cap ERROR: %q", line)
			}
		}
	}
	if got := listedNames(out); len(got) != 8 {
		t.Fatalf("--compact --all listed %v", got)
	}
}

func showFixture() dispatch.Response {
	var status strings.Builder
	for i := 1; i <= 30; i++ {
		status.WriteString("status line " + strings.Repeat("x", i%3) + string(rune('A'+i%26)) + "\n")
	}
	status.WriteString("token " + fakeLeakKey + "\n")
	meta, _ := json.Marshal(dispatch.Meta{Order: dispatch.Order{Name: "kit-run", Host: "oven", Repo: "kit"}, Branch: "d/kit-run"})
	result, _ := json.Marshal(dispatch.Result{End: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), Head: "abc1234", PR: "https://github.com/hev/kit/pull/9", Outcome: dispatch.OutcomeBlocked, Reason: "needs sudo"})
	return dispatch.Response{Files: map[string]string{
		"meta.json":   string(meta),
		"result.json": string(result),
		"order.md":    "---\nname: kit-run\n---\nORDER BODY\n",
		"status.md":   status.String(),
		"report.md":   "REPORT ONE\nREPORT TWO\n",
		"inbox.md":    "INBOX NOTE\n",
	}}
}

// Rule: --brief prints the one-screen summary and the last 10 lines of
// status.md and report.md, and never the other files or a key.
func TestDispatchShowBrief(t *testing.T) {
	var out bytes.Buffer
	if err := emitDispatchShowView(&out, showFixture(), false, dispatchShowView{brief: true}, nil); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{"Run:      kit-run", "Host:     oven", "State:    blocked", "Branch:   d/kit-run", "Head:     abc1234", "PR:       https://github.com/hev/kit/pull/9", "Decision: blocked: needs sudo", "--- status.md (last 10 lines) ---", "REPORT TWO", "[redacted]"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q:\n%s", want, s)
		}
	}
	for _, not := range []string{"ORDER BODY", "INBOX NOTE", "status line xA", fakeLeakKey, "--- meta.json ---"} {
		if strings.Contains(s, not) {
			t.Fatalf("--brief printed %q:\n%s", not, s)
		}
	}
	if n := strings.Count(s, "status line"); n != 9 { // 9 status lines + the key line
		t.Fatalf("--brief kept %d status lines:\n%s", n, s)
	}
}

// Rule: --section prints exactly the named sections, in order; --tail keeps
// the last N lines of each; logs come from the logs RPC.
func TestDispatchShowSectionAndTail(t *testing.T) {
	logs := func() (string, error) { return "log 1\nlog 2\nlog 3\n", nil }
	var out bytes.Buffer
	view, err := parseDispatchShowView(false, "report", true, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := emitDispatchShowView(&out, showFixture(), false, view, logs); err != nil {
		t.Fatal(err)
	}
	if out.String() != "REPORT ONE\nREPORT TWO\n" {
		t.Fatalf("--section report: %q", out.String())
	}
	out.Reset()
	view, err = parseDispatchShowView(false, "order, logs", true, 2, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := emitDispatchShowView(&out, showFixture(), false, view, logs); err != nil {
		t.Fatal(err)
	}
	want := "--- order ---\n---\nORDER BODY\n--- logs ---\nlog 2\nlog 3\n"
	if out.String() != want {
		t.Fatalf("--section order,logs --tail 2:\n%q\nwant\n%q", out.String(), want)
	}
	out.Reset()
	view, _ = parseDispatchShowView(false, "status", true, 1, true)
	if err := emitDispatchShowView(&out, showFixture(), false, view, logs); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), fakeLeakKey) || !strings.Contains(out.String(), "[redacted]") {
		t.Fatalf("--section status leaked a key: %q", out.String())
	}
	out.Reset()
	view, _ = parseDispatchShowView(false, "logs", true, 0, false)
	if err := emitDispatchShowView(&out, showFixture(), false, view, func() (string, error) { return "", errors.New("host gone") }); err == nil || !strings.Contains(err.Error(), "host gone") {
		t.Fatalf("logs failure not surfaced: %v", err)
	}
	// --tail alone tails every file of the default view.
	out.Reset()
	view, _ = parseDispatchShowView(false, "", false, 1, true)
	if err := emitDispatchShowView(&out, showFixture(), false, view, logs); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "--- report.md ---\nREPORT TWO\n") || strings.Contains(out.String(), "REPORT ONE") {
		t.Fatalf("--tail 1: %s", out.String())
	}
	// --json is the whole response, whatever view is asked for.
	out.Reset()
	if err := emitDispatchShowView(&out, showFixture(), true, dispatchShowView{brief: true, tail: 1}, logs); err != nil {
		t.Fatal(err)
	}
	var back dispatch.Response
	if err := json.Unmarshal(out.Bytes(), &back); err != nil || back.Files["order.md"] != showFixture().Files["order.md"] || back.Files["status.md"] != showFixture().Files["status.md"] {
		t.Fatalf("--json changed: %v %s", err, out.String())
	}
	// The default view is unchanged.
	out.Reset()
	if err := emitDispatchShowView(&out, showFixture(), false, dispatchShowView{}, logs); err != nil {
		t.Fatal(err)
	}
	var full bytes.Buffer
	printDispatchShow(&full, showFixture())
	if out.String() != full.String() {
		t.Fatal("default show view changed")
	}
}

// Rule: an unknown --section, --tail 0 or below, and --brief with --section
// are refused before any host is asked.
func TestDispatchShowRefusals(t *testing.T) {
	lsHome(t)
	asked := false
	dispatchInventory = func(dispatch.Config, string, *dispatch.ListFilter) map[string]dispatch.Response {
		asked = true
		return lsFixture()
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"show", "kit-run", "--section", "orders"}, `unknown section "orders"`},
		{[]string{"show", "kit-run", "--section", "status,"}, `unknown section ""`},
		{[]string{"show", "kit-run", "--tail", "0"}, "--tail must be a positive"},
		{[]string{"show", "kit-run", "--tail", "-3"}, "--tail must be a positive"},
		{[]string{"show", "kit-run", "--brief", "--section", "status"}, "mutually exclusive"},
	} {
		_, err := runDispatchView(t, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if strings.Contains(tc.want, "section \"") && !strings.Contains(err.Error(), "order, meta, context, status, report, logs") {
			t.Fatalf("%v: error does not name the sections: %v", tc.args, err)
		}
	}
	if asked {
		t.Fatal("a refused view still asked the hosts")
	}
}

func TestDispatchTagExactAcrossHosts(t *testing.T) {
	lsHome(t)
	dispatchInventory = func(dispatch.Config, string, *dispatch.ListFilter) map[string]dispatch.Response {
		inv := map[string]dispatch.Response{}
		for host, tag := range map[string]string{"east": "map-42", "west": "map-42", "legacy": "", "other": "map-420"} {
			row := dispatch.Row{Kind: "run", State: "done", Meta: dispatch.Meta{Order: dispatch.Order{Name: "shared", Tag: tag, Issue: "MAP-42"}}}
			inv[host] = dispatch.Response{Names: []string{"unrelated"}, Rows: []dispatch.Row{row}}
		}
		return inv
	}
	for _, live := range []bool{true, false} {
		args := []string{"ls", "--tag", "MAP-42", "--all"}
		if live {
			args = append(args, "--live")
		}
		out, err := runDispatchView(t, args...)
		if err != nil || strings.Count(out, "shared") != 2 || !strings.Contains(out, "east") || !strings.Contains(out, "west") {
			t.Fatalf("%s %v", out, err)
		}
		out, err = runDispatchView(t, append(args, "--json")...)
		if err != nil || strings.Contains(out, "unrelated") || strings.Count(out, "shared") != 2 || strings.Contains(out, "map-420") {
			t.Fatalf("%s %v", out, err)
		}
	}
	for _, v := range []string{"", "*", "a/b", "a b"} {
		if _, err := runDispatchView(t, "ls", "--tag", v); err == nil {
			t.Fatal("invalid tag accepted")
		}
	}
}
