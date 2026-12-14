package dispatch

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatchtag"
)

func TestTagPrecedenceAndBounds(t *testing.T) {
	o := Order{Name: "first", Issue: "MAP-42", Tag: "explicit"}
	if ResolveTag(o, "parent", "owner") != "explicit" {
		t.Fatal("order tag lost")
	}
	o.Tag = ""
	if ResolveTag(o, "parent", "owner") != "parent" || ResolveTag(o, "", "owner") != "owner" {
		t.Fatal("owner precedence")
	}
	for _, watcher := range []string{"", "follow-watch", "expedite-watch"} {
		if ResolveTag(o, "", watcher) != "map-42" {
			t.Fatal("watcher pooled sibling orders")
		}
	}
	o.Issue = ""
	if ResolveTag(o, "", "") != "first" {
		t.Fatal("order fallback")
	}
	for _, v := range []string{"", "Bad", "a b", "-a", "a/b", strings.Repeat("x", 65), "sk-fixture0123456789abcdefghijklmno"} {
		_, err := Parse(strings.Replace(good, "repo:", "tag: "+v+"\nrepo:", 1))
		if err == nil || (len(v) > 5 && strings.Contains(err.Error(), v)) {
			t.Errorf("invalid tag accepted or disclosed: %v", err)
		}
	}
	o.Issue = "https://example.test/private/42"
	a := ResolveTag(o, "", "")
	o.Name = "second"
	if !dispatchtag.ValidTag(a) || a != ResolveTag(o, "", "") || strings.Contains(a, "private") {
		t.Fatal("unsafe or unstable issue tag")
	}
	o.Issue = ""
	o.Name = strings.Repeat("a", 90)
	if !dispatchtag.ValidTag(ResolveTag(o, "", "")) || !dispatchtag.ValidTag(strings.Repeat("x", 64)) {
		t.Fatal("long existing name or boundary")
	}
}

func TestTagIsolationAndUntracedWorkers(t *testing.T) {
	t.Setenv("HEV_DISPATCH_TAG", "ambient")
	t.Setenv("HEV_RUN", "")
	if dispatchtag.WorkerTag() != "" {
		t.Fatal("ambient tag inherited")
	}
	for _, tag := range []string{"", "group"} {
		m := Meta{Order: Order{Name: "sample", Tag: tag}, Untraced: SwarmUntraced("owner")}
		env := strings.Join(workerEnvironment(m, []string{"hev_dispatch_tag=ambient", "HEV_RUN=other", "TRACEPARENT=ambient"}, []string{"HEV_DISPATCH_TAG=ambient"}), " ")
		if strings.Contains(env, "ambient") || strings.Contains(env, "TRACE") || strings.Contains(env, "HEV_DISPATCH_TAG=") != (tag != "") {
			t.Fatal(env)
		}
	}
}

func TestTagSurvivesRetryAndRework(t *testing.T) {
	start, end := classHost(t)
	if err := start("alpha", "sample", "code"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_DISPATCH_TAG", "different")
	for _, action := range []string{"retry", "rework"} {
		end("sample")
		if _, err := Handle(Request{Action: action, Name: "sample", Note: "Continue."}); err != nil {
			t.Fatal(err)
		}
		if got := TagAttribution(filepath.Join(Root(), "sample", "wt")); got != "alpha" {
			t.Fatalf("%s got %q", action, got)
		}
	}
}

func TestTagGrantCarriesNoAuthority(t *testing.T) {
	text, err := taggedOrder(good, "group")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewHEVDGrantBody(Request{Action: "start", Name: "example", Order: text})
	if err != nil {
		t.Fatal(err)
	}
	q, err := HEVDGrantRequest(b, "member")
	if err != nil {
		t.Fatal(err)
	}
	o, err := Parse(q.Order)
	if err != nil || o.Tag != "group" || q.Orchestrator != "" || q.Meta.RequestedBy != "" || q.Meta.TraceID != "" {
		t.Fatal("grant provenance")
	}
}

func TestTagSwarmKeepsParentOnReconcile(t *testing.T) {
	swarmHome(t)
	t.Setenv("HEV_RUN", "parent")
	t.Setenv("HEV_DISPATCH_TAG", "map-42")
	text := swarmFile(partitionRole, roleBody("migrate"))
	swarmUp(t, text)
	t.Setenv("HEV_DISPATCH_TAG", "different")
	swarmUp(t, text)
	_, st, err := loadSwarm("sw")
	if err != nil || st.Tag != "map-42" {
		t.Fatalf("swarm tag %q %v", st.Tag, err)
	}
	ops := newFakeSwarmOps()
	tick(t, ops, time.Now().UTC())
	if len(ops.orders) == 0 {
		t.Fatal("no units started")
	}
	for _, text := range ops.orders {
		o, err := Parse(text)
		if err != nil || o.Tag != "map-42" {
			t.Fatalf("unit tag %q %v", o.Tag, err)
		}
	}
}

func TestTagJoiningCoordinatorCannotRetagOrGrantScope(t *testing.T) {
	orchHome(t)
	var inv Response
	for _, o := range []Order{
		{Name: "sample", Host: "east", Repo: "app", Issue: "REL-42"},
		{Name: "second", Host: "west", Repo: "app", Issue: "REL-42"},
		{Name: "sample", Host: "west", Repo: "app", Issue: "OTHER-42"},
	} {
		o.Tag = ResolveTag(o, "", "")
		inv.Rows = append(inv.Rows, Row{Meta: Meta{Order: o}})
	}
	check := func() {
		t.Helper()
		if inv.Rows[0].Tag != "rel-42" || inv.Rows[1].Tag != "rel-42" || inv.Rows[2].Tag != "other-42" {
			t.Fatal("sibling grouping changed")
		}
	}
	check()
	spec := applyOrch(t)
	if err := addOrchestratorRows(&inv); err != nil {
		t.Fatal(err)
	}
	check()
	if inv.Rows[0].Orchestrator != spec.Name || inv.Rows[1].Orchestrator != spec.Name || inv.Rows[2].Orchestrator != "" {
		t.Fatal("unexpected coordinator scope")
	}
	unrelated := inv.Rows[2].Order
	unrelated.Tag = "rel-42"
	if spec.Includes(unrelated) {
		t.Fatal("tag granted scope")
	}
}
