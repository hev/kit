package dispatch

import (
	"path/filepath"
	"strings"
	"testing"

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
}
