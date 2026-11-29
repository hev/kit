package followthrough

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/hev/kit/internal/dispatch"
)

type fakeDriver struct {
	events  []string
	row     dispatch.Row
	pr      PR
	err     error
	reports []string
}

func (f *fakeDriver) Inbox(context.Context) error {
	f.events = append(f.events, "inbox-and-chats")
	return nil
}
func (f *fakeDriver) Inspect(context.Context, Run) (dispatch.Row, PR, error) {
	f.events = append(f.events, "inspect-gh")
	return f.row, f.pr, f.err
}
func (f *fakeDriver) Amend(_ context.Context, _ Run, s string) error {
	f.events = append(f.events, "amend:"+s)
	return nil
}
func (f *fakeDriver) Merge(context.Context, Run, string, string) error {
	f.events = append(f.events, "merge")
	return nil
}
func (f *fakeDriver) Report(_ context.Context, s string) error {
	f.events = append(f.events, "report")
	f.reports = append(f.reports, s)
	return nil
}
func green() PR {
	var p PR
	_ = json.Unmarshal([]byte(`{"headRefOid":"head","state":"OPEN","statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS"}]}`), &p)
	return p
}
func TestCollectExactReplySnapshot(t *testing.T) {
	rows := []dispatch.Row{}
	for _, v := range []struct{ name, reply, state, until string }{{"a", "desk/foh", "done", ""}, {"b", "other/foh", "done", ""}, {"c", "desk/foh", "merged", ""}, {"d", "desk/foh", "abandoned", ""}, {"e", "desk/foh", "running", "all followed runs merged or abandoned"}, {"f", "desk/foh-extra", "done", ""}} {
		rows = append(rows, dispatch.Row{Meta: dispatch.Meta{Order: dispatch.Order{Name: v.name, Reply: v.reply, Until: v.until, Repo: "sample"}}, State: v.state})
	}
	inv := map[string]dispatch.Response{"worker": {Rows: rows}}
	runs, err := Collect(inv, "desk/foh")
	if err != nil || len(runs) != 1 || runs[0].Name != "a" {
		t.Fatalf("%+v %v", runs, err)
	}
	inv["offline"] = dispatch.Response{Error: "offline"}
	if _, err = Collect(inv, "desk/foh"); err == nil {
		t.Fatal("partial snapshot accepted")
	}
}

// Runs ordered as Adams-MacBook-Air/X before the shared host label belong
// to the session now addressed as macbook/X, and the other way round.
func TestCollectLegacyLaptopReply(t *testing.T) {
	rows := []dispatch.Row{}
	for _, v := range []struct{ name, reply string }{{"legacy", "Adams-MacBook-Air/foh-hev-6"}, {"lower", "adams-macbook-air/foh-hev-6"}, {"new", "macbook/foh-hev-6"}, {"other", "macbook/foh-hev-7"}, {"mini", "mini/foh-hev-6"}} {
		rows = append(rows, dispatch.Row{Meta: dispatch.Meta{Order: dispatch.Order{Name: v.name, Reply: v.reply, Repo: "sample"}}, State: "done"})
	}
	inv := map[string]dispatch.Response{"worker": {Rows: rows}}
	for _, own := range []string{"macbook/foh-hev-6", "Adams-MacBook-Air/foh-hev-6"} {
		runs, err := Collect(inv, own)
		if err != nil || len(runs) != 3 {
			t.Fatalf("%s: %+v %v", own, runs, err)
		}
		for _, r := range runs {
			if r.Name == "other" || r.Name == "mini" {
				t.Fatalf("%s collected %s", own, r.Name)
			}
		}
	}
}

func TestRoundPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, authority, change, want string
		merged, done                  bool
	}{
		{"queued with pending amendment", "review", "queued", "queued; waiting", false, false},
		{"review never merges", "review", "", "requires your merge", false, false},
		{"merge verified green", "merge-on-green", "", "merged verified", true, false},
		{"no checks", "merge-on-green", "empty", "waiting for green", false, false},
		{"pending", "merge-on-green", "pending", "waiting for green", false, false},
		{"failed", "merge-on-green", "failed", "waiting for green", false, false},
		{"stale review", "merge-on-green", "stale", "awaiting review", false, false},
		{"no verification", "merge-on-green", "unverified", "awaiting review", false, false},
		{"rework", "review", "rework", "via amend", false, false},
		{"already merged", "review", "merged", "closed", false, true},
		{"explicit abandoned", "review", "abandoned", "closed", false, true},
		{"inaccessible", "merge-on-green", "error", "[needs you]", false, false},
		{"closed unmerged", "merge-on-green", "closed", "not open", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDriver{row: dispatch.Row{PR: "https://example.com/pr/1", State: "done"}, pr: green()}
			ev := Evidence{Head: "head", Reviewed: true, Verified: true}
			switch tc.change {
			case "queued":
				f.row.State = "queued"
				f.row.PR = ""
				ev.Amend = "pending change"
			case "empty":
				f.pr.Checks = nil
			case "pending":
				f.pr.Checks[0].Status = "IN_PROGRESS"
			case "failed":
				f.pr.Checks[0].Conclusion = "FAILURE"
			case "stale":
				ev.Head = "old"
			case "unverified":
				ev.Verified = false
			case "rework":
				ev.Amend = "complete amended order"
			case "merged":
				f.pr.State = "MERGED"
			case "abandoned":
				ev.Abandoned = true
			case "error":
				f.err = errors.New("gh unavailable")
			case "closed":
				f.pr.State = "CLOSED"
			}
			p := Plan{Authority: tc.authority, Runs: []Run{{Host: "worker", Name: "task"}}}
			done, err := Round(context.Background(), p, map[string]Evidence{"worker/task": ev}, f)
			if err != nil || done != tc.done {
				t.Fatalf("done=%v err=%v", done, err)
			}
			if f.events[0] != "inbox-and-chats" || (tc.change != "abandoned" && (len(f.events) < 3 || f.events[1] != "inspect-gh")) {
				t.Fatalf("ordering %v", f.events)
			}
			merged := false
			for _, event := range f.events {
				merged = merged || event == "merge"
			}
			if merged != tc.merged {
				t.Fatalf("merge calls %v", f.events)
			}
			if !strings.Contains(f.reports[0], tc.want) {
				t.Fatal(f.reports)
			}
			if tc.change == "rework" && !strings.Contains(strings.Join(f.events, " "), "amend:complete amended order") {
				t.Fatal(f.events)
			}
		})
	}
}
func TestUnknownAuthorityFailsBeforeWork(t *testing.T) {
	f := &fakeDriver{}
	if _, err := Round(context.Background(), Plan{Authority: "admin"}, nil, f); err == nil || len(f.events) > 0 {
		t.Fatal("invalid authority ran")
	}
}

func TestMatchesReplyBareSession(t *testing.T) {
	if !MatchesReply("foh-kit-6", "macbook/foh-kit-6") {
		t.Fatal("bare session should match qualified own address")
	}
	if !MatchesReply("Adams-MacBook-Air/foh-kit-6", "macbook/foh-kit-6") {
		t.Fatal("mac alias should match")
	}
	if MatchesReply("foh-kit-7", "macbook/foh-kit-6") {
		t.Fatal("different bare session should not match")
	}
	if MatchesReply("mini/foh-kit-6", "macbook/foh-kit-6") {
		t.Fatal("different host should not match")
	}
	if MatchesReply("", "macbook/foh-kit-6") {
		t.Fatal("empty reply should not match")
	}
	inv := map[string]dispatch.Response{
		"oven": {Rows: []dispatch.Row{
			{Meta: dispatch.Meta{Order: dispatch.Order{Name: "bare-run", Repo: "kit", Reply: "foh-kit-6"}}, State: "done"},
			{Meta: dispatch.Meta{Order: dispatch.Order{Name: "other-host", Repo: "kit", Reply: "mini/foh-kit-6"}}, State: "done"},
		}},
	}
	runs, err := Collect(inv, "macbook/foh-kit-6")
	if err != nil || len(runs) != 1 || runs[0].Name != "bare-run" {
		t.Fatalf("Collect = %v, %v", runs, err)
	}
}

func TestAmendBoundToReviewedHead(t *testing.T) {
	for _, tc := range []struct {
		name, evidenceHead, state string
		noPR, amend               bool
	}{
		{"stale PR", "old", "done", false, false},
		{"current PR", "head", "done", false, true},
		{"running PR", "head", "running", false, false},
		{"stale run", "old", "done", true, false},
		{"current run", "head", "done", true, true},
		{"running run", "head", "running", true, false},
		{"missing head", "", "done", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDriver{row: dispatch.Row{PR: "https://example.com/pr/1", Head: "head", State: tc.state}, pr: green()}
			if tc.noPR {
				f.row.PR = ""
				f.pr = PR{}
			}
			if tc.name == "missing head" {
				f.row.Head = ""
			}
			evidence := map[string]Evidence{"worker/task": {Head: tc.evidenceHead, Amend: "rework"}}
			_, err := Round(context.Background(), Plan{Authority: "review", Runs: []Run{{Host: "worker", Name: "task"}}}, evidence, f)
			if err != nil {
				t.Fatal(err)
			}
			amended := false
			for _, event := range f.events {
				amended = amended || event == "amend:rework"
			}
			if amended != tc.amend {
				t.Fatalf("events: %v", f.events)
			}
			if !tc.amend && tc.state != "running" && !strings.Contains(f.reports[0], "awaiting review of head") {
				t.Fatal(f.reports)
			}
		})
	}
}

// A closed run (hev dispatch close) is settled: not collected into a new
// snapshot, and a round reports it closed without asking for anything.
func TestClosedRunIsSettled(t *testing.T) {
	rows := []dispatch.Row{
		{Meta: dispatch.Meta{Order: dispatch.Order{Name: "open", Reply: "desk/foh", Repo: "sample"}}, State: "blocked"},
		{Meta: dispatch.Meta{Order: dispatch.Order{Name: "shut", Reply: "desk/foh", Repo: "sample"}}, State: dispatch.StateClosed},
	}
	runs, err := Collect(map[string]dispatch.Response{"worker": {Rows: rows}}, "desk/foh")
	if err != nil || len(runs) != 1 || runs[0].Name != "open" {
		t.Fatalf("%+v %v", runs, err)
	}
	d := &fakeDriver{row: dispatch.Row{State: dispatch.StateClosed, ClosedReason: "superseded by mini/shut-b"}, pr: green()}
	all, err := Round(context.Background(), Plan{Authority: "merge-on-green", Runs: []Run{{Host: "worker", Name: "shut"}}}, nil, d)
	if err != nil || !all || len(d.reports) != 1 || d.reports[0] != "worker/shut: closed (superseded by mini/shut-b)" {
		t.Fatalf("%v %v %+v", all, err, d.reports)
	}
	for _, e := range d.events {
		if e == "merge" || strings.HasPrefix(e, "amend:") {
			t.Fatalf("closed run acted on: %v", d.events)
		}
	}
}

func scopedInventory() map[string]dispatch.Response {
	row := func(name, reply, state string) dispatch.Row {
		return dispatch.Row{Meta: dispatch.Meta{Order: dispatch.Order{Name: name, Repo: "kit", Reply: reply}}, State: state}
	}
	return map[string]dispatch.Response{
		"oven": {Rows: []dispatch.Row{
			row("task", "desk/foh", "done"),
			row("merged-task", "desk/foh", "merged"),
			row("other-session", "desk/else", "done"),
			{Meta: dispatch.Meta{Order: dispatch.Order{Name: "follow-1", Reply: "desk/foh", Until: FollowUntil}}, State: "running"},
		}},
		"win-oven": {Error: "ssh: connect to host 100.107.229.73 port 22: Operation timed out (/home/someone/.ssh/config)"},
	}
}

// Rule: only required hosts must answer. An unreachable discovery host is
// skipped (and reported), an unreachable required host fails closed, and no
// error carries the transport text, which can hold addresses or local paths.
func TestCollectScopedRequiredHosts(t *testing.T) {
	runs, skipped, err := CollectScoped(scopedInventory(), "desk/foh", Scope{Required: map[string]bool{"oven": true}})
	if err != nil || len(runs) != 1 || runs[0].Host != "oven" || runs[0].Name != "task" || strings.Join(skipped, ",") != "win-oven" {
		t.Fatalf("discovery host must be skipped: %+v %v %v", runs, skipped, err)
	}
	for _, required := range []map[string]bool{{"win-oven": true}, {"oven": true, "win-oven": true}} {
		_, _, err = CollectScoped(scopedInventory(), "desk/foh", Scope{Required: required})
		if err == nil || !strings.Contains(err.Error(), "win-oven") {
			t.Fatalf("required unreachable host must fail closed: %v", err)
		}
		for _, leak := range []string{"100.107", "/home/", "ssh:"} {
			if strings.Contains(err.Error(), leak) {
				t.Fatalf("error leaks transport detail %q: %v", leak, err)
			}
		}
	}
	inv := scopedInventory()
	delete(inv, "oven")
	if _, _, err = CollectScoped(inv, "desk/foh", Scope{Required: map[string]bool{"oven": true}}); err == nil {
		t.Fatal("a required host missing from the inventory must fail closed")
	}
	// The unscoped Collect keeps failing closed on any unreachable host.
	if _, err = Collect(scopedInventory(), "desk/foh"); err == nil {
		t.Fatal("Collect must stay fail-closed")
	}
}

// Rule: an explicit run target is followed only if it exists on its host,
// replies to this session, is not settled and is not an orchestrator.
func TestCollectScopedExplicitRuns(t *testing.T) {
	req := map[string]bool{"oven": true}
	runs, skipped, err := CollectScoped(scopedInventory(), "desk/foh", Scope{Required: req, Runs: []Run{{Host: "oven", Name: "task"}, {Host: "oven", Name: "task"}}})
	if err != nil || len(runs) != 1 || runs[0].Name != "task" || runs[0].Repo != "kit" || len(skipped) != 1 {
		t.Fatalf("explicit run must be kept once: %+v %v %v", runs, skipped, err)
	}
	for name, want := range map[string]string{"missing": "not found", "merged-task": "already merged", "other-session": "does not reply", "follow-1": "orchestrator"} {
		_, _, err = CollectScoped(scopedInventory(), "desk/foh", Scope{Required: req, Runs: []Run{{Host: "oven", Name: name}}})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: want %q, got %v", name, want, err)
		}
	}
	_, _, err = CollectScoped(scopedInventory(), "desk/foh", Scope{Required: map[string]bool{"oven": true, "win-oven": true}, Runs: []Run{{Host: "win-oven", Name: "task"}}})
	if err == nil || !strings.Contains(err.Error(), "win-oven") {
		t.Fatalf("run on unreachable host must fail closed: %v", err)
	}
	// A target whose host was not made required still cannot be read from a failed host.
	_, _, err = CollectScoped(scopedInventory(), "desk/foh", Scope{Required: req, Runs: []Run{{Host: "win-oven", Name: "task"}}})
	if err == nil {
		t.Fatal("run on skipped host must fail closed")
	}
}
