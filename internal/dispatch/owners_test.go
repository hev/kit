package dispatch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestOwnerAddressRule(t *testing.T) {
	for _, c := range []struct{ reply, host, want string }{
		// A bare session is on the machine that sent the order.
		{"foh-hev", "macbook", "macbook/foh-hev"},
		{"macbook/foh-hev", "oven", "macbook/foh-hev"},
		// Mac aliases fold to one host label, as peers addresses do.
		{"Adams-MacBook-Air/foh-hev", "oven", "macbook/foh-hev"},
		{"foh-hev", "Adams-Mac-mini", "mini/foh-hev"},
		{" oven/d-run ", "macbook", "oven/d-run"},
		// No reply, or one with no host to resolve to, has no owner.
		{"", "macbook", ""},
		{"   ", "macbook", ""},
		{"foh-hev", "", ""},
		{"/foh-hev", "macbook", ""},
		{"macbook/", "macbook", ""},
	} {
		if got := OwnerAddress(c.reply, c.host); got != c.want {
			t.Errorf("OwnerAddress(%q, %q) = %q, want %q", c.reply, c.host, got, c.want)
		}
	}
}

// LocalOwners counts open runs and live orchestrators by resolved owner:
// running, halting, queued, blocked and needs-review runs count; done,
// closed, failed, halted, forwarded and imported runs do not; live
// orchestrators count; stopped, complete and handed-off ones do not.
func TestLocalOwnersCountsOpenWorkByOwner(t *testing.T) {
	orchHome(t)
	if err := os.MkdirAll(Root(), 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-time.Hour)
	end := start.Add(time.Minute)
	fromMac := func(m Meta) Meta {
		m.Asks = []AskSpan{{Kind: AskIntake, Caller: Caller{Host: "Adams-MacBook-Air", Session: "foh-hev"}}}
		return m
	}
	run := func(name string, live bool, m Meta, r *Result) {
		t.Helper()
		dir := filepath.Join(Root(), name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		m.Name, m.Start = name, start
		if err := WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
			t.Fatal(err)
		}
		if r != nil {
			r.Start = start
			if err := WriteJSON(filepath.Join(dir, "result.json"), r); err != nil {
				t.Fatal(err)
			}
		}
		if live {
			if err := writeProcessRecord(filepath.Join(dir, "supervisor.json"), os.Getpid()); err != nil {
				t.Fatal(err)
			}
		}
	}
	reply := func(r string) Meta {
		return Meta{Order: Order{Reply: r, Repo: "/home/hev/secret-repo"}, Branch: "d/secret-branch", LaunchEnv: []string{"SECRET_TOKEN"}, ResolvedRepo: "/home/hev/workspace/secret"}
	}

	// Counted, all under macbook/foh-hev: a bare reply from macbook and the
	// qualified one are one owner.
	run("bare-running", true, fromMac(reply("foh-hev")), &Result{})
	run("qualified-running", true, reply("macbook/foh-hev"), &Result{})
	run("alias-blocked", false, reply("Adams-MacBook-Air/foh-hev"), &Result{End: end, Outcome: OutcomeBlocked})
	run("needs-review", false, fromMac(reply("foh-hev")), &Result{End: end, NeedsReview: true})
	run("needs-decision", false, reply("macbook/foh-hev"), &Result{End: end, Outcome: OutcomeNeedsDecision, Key: "db"})
	halting := fromMac(reply("foh-hev"))
	run("halting", true, halting, &Result{})
	if err := os.WriteFile(filepath.Join(Root(), "halting", "stop"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Counted under another owner; a bare reply with no recorded sender is
	// on this host, where its notices are sent from.
	run("oven-owner", true, reply("foh-oven"), &Result{})
	// Not counted.
	run("done", false, reply("macbook/foh-hev"), &Result{End: end})
	run("closed", false, reply("macbook/foh-hev"), &Result{End: end, NeedsReview: true, ClosedAt: end})
	run("failed", false, reply("macbook/foh-hev"), &Result{End: end, ExitCode: 1})
	run("halted", false, reply("macbook/foh-hev"), &Result{End: end, Halted: true})
	fwd := reply("macbook/foh-hev")
	fwd.Forward = &Host{SSH: "oven"}
	run("forwarded", true, fwd, &Result{})
	imp := reply("macbook/foh-hev")
	imp.Imported = true
	run("imported", true, imp, &Result{})
	run("no-reply", true, Meta{}, &Result{})
	// Queued: counted, unless forwarded.
	queued := func(name string, m Meta) {
		t.Helper()
		m.Name = name
		if err := os.MkdirAll(filepath.Join(Root(), ".queue"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := WriteJSON(queuePath(name), queueEntry{Request: Request{Name: name, Meta: m}, Enqueued: start}); err != nil {
			t.Fatal(err)
		}
	}
	queued("queued", fromMac(reply("foh-hev")))
	queued("queued-fwd", fwd)

	orch := func(name, reply, state, control string, live bool) {
		t.Helper()
		text := strings.Replace(strings.Replace(orchestratorExample, "name: release-train", "name: "+name, 1), "reply: owner", "reply: "+reply, 1)
		s, err := ApplyOrchestrator(text, false)
		if err != nil {
			t.Fatal(err)
		}
		if state != "" {
			var st OrchestratorState
			if err = readJSON(filepath.Join(OrchestratorDir(s.Name), "state.json"), &st); err != nil {
				t.Fatal(err)
			}
			st.State = state
			if err = WriteJSON(filepath.Join(OrchestratorDir(s.Name), "state.json"), st); err != nil {
				t.Fatal(err)
			}
		}
		if control != "" {
			if err = os.WriteFile(filepath.Join(OrchestratorDir(s.Name), control), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if live {
			if err = writeProcessRecord(filepath.Join(OrchestratorDir(s.Name), "supervisor.json"), os.Getpid()); err != nil {
				t.Fatal(err)
			}
		}
	}
	orch("live-orch", "macbook/foh-hev", "", "", true)
	orch("live-bare", "foh-local", "", "", true)
	orch("asleep", "macbook/foh-hev", "", "", false)
	orch("stopped", "macbook/foh-hev", "", "stop", true)
	orch("complete", "macbook/foh-hev", "complete", "", true)
	orch("handed-off", "macbook/foh-hev", "handed-off", "", true)

	got, err := LocalOwners()
	if err != nil {
		t.Fatal(err)
	}
	want := []OwnerCount{
		{Owner: "macbook/foh-hev", Runs: 7, Orchestrators: 1},
		{Owner: "test-host/foh-local", Orchestrators: 1},
		{Owner: "test-host/foh-oven", Runs: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("owners\n got %+v\nwant %+v", got, want)
	}
	// The counts carry owners only: no repo path, branch or env.
	b, _ := json.Marshal(got)
	for _, secret := range []string{"secret-repo", "secret-branch", "SECRET_TOKEN", "/home/hev"} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("owner counts carry %q: %s", secret, b)
		}
	}
	// Every counted run is a row dispatch ls shows by default.
	ls, err := Handle(Request{Action: "list", APILocalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range ls.Rows {
		if OwnerRunRow(row) && !VisibleByDefault(row) {
			t.Errorf("counted row %s (%s) hidden from dispatch ls", row.Name, row.State)
		}
	}
}

func TestLocalOwnersWithoutDispatchState(t *testing.T) {
	orchHome(t)
	got, err := LocalOwners()
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}
