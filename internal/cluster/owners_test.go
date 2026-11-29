package cluster

import (
	"encoding/json"
	"fmt"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
)

func TestOwnerAddressRule(t *testing.T) {
	// Kept: HOST/SESSION peers addresses.
	for _, s := range []string{"macbook/foh-kit-15", "oven/d-run_1", "mini/o-release.train", "a/b"} {
		if !validOwner(s) {
			t.Errorf("valid owner %q refused", s)
		}
	}
	// Refused: bare, empty parts, paths, spaces, URLs, flags, dot paths,
	// control characters and anything over MaxOwnerLen.
	for _, s := range []string{"", "foh-kit", "/foh", "macbook/", "a/b/c", "/home/hev/repo", "mac book/foh", "https://x/y", "-h/foh", "macbook/-rf", "../foh", "macbook/..", "mac\nbook/foh", "macbook/foh\x00", "macbook/" + strings.Repeat("x", MaxOwnerLen)} {
		if validOwner(s) {
			t.Errorf("invalid owner %q accepted", s)
		}
	}
	if !validOwner("m/" + strings.Repeat("x", MaxOwnerLen-2)) {
		t.Error("owner at the cap refused")
	}
}

func TestNewOwnerSummarySumsDropsAndTruncates(t *testing.T) {
	at := time.Date(2026, 11, 29, 15, 0, 0, 500, time.UTC)
	s := NewOwnerSummary([]OwnerCount{
		{Owner: "macbook/foh-hev", Runs: 1},
		{Owner: "macbook/foh-hev", Runs: 1, Orchestrators: 1},
		{Owner: "macbook/" + strings.Repeat("x", MaxOwnerLen), Runs: 9},
		{Owner: "/home/hev/workspace/kit", Runs: 9},
		{Owner: "oven/foh-x", Runs: -1, Orchestrators: 5},
		{Owner: "oven/idle"},
	}, at)
	want := OwnerSummary{Owners: []OwnerCount{{"macbook/foh-hev", 2, 1}}, At: at.Truncate(time.Second)}
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("summary %+v, want %+v", s, want)
	}
	// Nothing open is an empty list, not nil.
	if e := NewOwnerSummary(nil, at); e.Owners == nil || len(e.Owners) != 0 || e.Truncated {
		t.Fatalf("empty summary %+v", e)
	}
	var many []OwnerCount
	for i := range MaxOwners + 10 {
		many = append(many, OwnerCount{Owner: fmt.Sprintf("h/s%03d", i), Runs: i + 1})
	}
	big := NewOwnerSummary(many, at)
	if len(big.Owners) != MaxOwners || !big.Truncated {
		t.Fatalf("kept %d truncated=%v", len(big.Owners), big.Truncated)
	}
	// Ordered by count: the largest are the ones kept.
	if big.Owners[0].Owner != fmt.Sprintf("h/s%03d", MaxOwners+9) || big.Owners[MaxOwners-1].Owner != "h/s010" {
		t.Fatalf("order %v ... %v", big.Owners[0], big.Owners[MaxOwners-1])
	}
	if !big.valid(at) {
		t.Fatal("a full truncated summary must be valid on the wire")
	}
	exact := NewOwnerSummary(many[:MaxOwners], at)
	if len(exact.Owners) != MaxOwners || exact.Truncated {
		t.Fatalf("exactly MaxOwners: %d truncated=%v", len(exact.Owners), exact.Truncated)
	}
	// The worst case, every owner at the length cap, still fits one summary.
	var long []OwnerCount
	for i := range MaxOwners {
		long = append(long, OwnerCount{Owner: fmt.Sprintf("h/%0*d", MaxOwnerLen-2, i), Runs: maxActivityCount, Orchestrators: maxActivityCount})
	}
	if w := NewOwnerSummary(long, at); !w.valid(at) {
		t.Fatal("worst-case summary exceeds the wire bound")
	}
}

func TestOwnerTableAcceptsAndRejectsRemote(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	tab := newOwnerTable("alpha")
	tab.now = func() time.Time { return now }
	good := ownerWire{"bravo", OwnerSummary{Owners: []OwnerCount{{"macbook/foh-kit-15", 2, 1}}, At: now.Add(-time.Second)}}
	if e := tab.accept(good, false); e != nil {
		t.Fatalf("good summary rejected: %v", e)
	}
	if s, ok := tab.get("bravo"); !ok || !reflect.DeepEqual(s, good.OwnerSummary) {
		t.Fatalf("good summary not merged: %+v %v", s, ok)
	}
	// An empty list is accepted: nothing is open there.
	if e := tab.accept(ownerWire{"charlie", OwnerSummary{Owners: []OwnerCount{}, At: now}}, false); e != nil {
		t.Fatal(e)
	}
	var tooMany []OwnerCount
	for i := range MaxOwners + 1 {
		tooMany = append(tooMany, OwnerCount{fmt.Sprintf("h/s%d", i), 1, 0})
	}
	bad := map[string]ownerWire{
		"no owners field":   {"bravo", OwnerSummary{At: now}},
		"too many owners":   {"bravo", OwnerSummary{Owners: tooMany, At: now}},
		"negative runs":     {"bravo", OwnerSummary{Owners: []OwnerCount{{"macbook/foh", -1, 0}}, At: now}},
		"negative orch":     {"bravo", OwnerSummary{Owners: []OwnerCount{{"macbook/foh", 1, -2}}, At: now}},
		"absurd runs":       {"bravo", OwnerSummary{Owners: []OwnerCount{{"macbook/foh", maxActivityCount + 1, 0}}, At: now}},
		"zero counts":       {"bravo", OwnerSummary{Owners: []OwnerCount{{"macbook/foh", 0, 0}}, At: now}},
		"duplicate owner":   {"bravo", OwnerSummary{Owners: []OwnerCount{{"macbook/foh", 1, 0}, {"macbook/foh", 1, 0}}, At: now}},
		"bare owner":        {"bravo", OwnerSummary{Owners: []OwnerCount{{"foh-hev", 1, 0}}, At: now}},
		"path owner":        {"bravo", OwnerSummary{Owners: []OwnerCount{{"/home/hev/x", 1, 0}}, At: now}},
		"empty owner":       {"bravo", OwnerSummary{Owners: []OwnerCount{{"", 1, 0}}, At: now}},
		"long owner":        {"bravo", OwnerSummary{Owners: []OwnerCount{{"m/" + strings.Repeat("x", MaxOwnerLen), 1, 0}}, At: now}},
		"zero time":         {"bravo", OwnerSummary{Owners: []OwnerCount{}}},
		"future time":       {"bravo", OwnerSummary{Owners: []OwnerCount{}, At: now.Add(time.Hour)}},
		"invalid node name": {"bra vo", OwnerSummary{Owners: []OwnerCount{}, At: now}},
		"empty node name":   {"", OwnerSummary{Owners: []OwnerCount{}, At: now}},
		"newer but invalid": {"bravo", OwnerSummary{Owners: []OwnerCount{{"x", 1, 0}}, At: now}},
	}
	for name, w := range bad {
		if e := tab.accept(w, false); e == nil {
			t.Errorf("%s: accepted", name)
		}
		if s, _ := tab.get("bravo"); !reflect.DeepEqual(s, good.OwnerSummary) {
			t.Fatalf("%s: merged into bravo: %+v", name, s)
		}
	}
	// An older summary never replaces a newer one.
	_ = tab.accept(ownerWire{"bravo", OwnerSummary{Owners: []OwnerCount{}, At: now.Add(-time.Minute)}}, false)
	if s, _ := tab.get("bravo"); !reflect.DeepEqual(s, good.OwnerSummary) {
		t.Fatalf("older summary replaced newer: %+v", s)
	}
	// Others cannot speak for this node.
	_ = tab.accept(ownerWire{"alpha", OwnerSummary{Owners: []OwnerCount{{"x/y", 1, 0}}, At: now}}, false)
	if _, ok := tab.get("alpha"); ok {
		t.Fatal("remote summary about self merged")
	}

	// The wire forms: a malformed or oversized reliable message is
	// rejected, a well-formed one merges.
	n := node(t, "alpha", nil, nil)
	fresh := time.Now().UTC().Truncate(time.Second)
	ok, _ := json.Marshal(ownerMessage{&ownerWire{"delta", OwnerSummary{Owners: []OwnerCount{{"macbook/foh-kit-15", 1, 0}}, At: fresh}}})
	n.NotifyMsg(ok)
	for _, b := range [][]byte{
		[]byte(`{"owner_summary":{"node":"echo","owners":[{"owner":"macbook/foh","runs":"many"}],"at":"` + fresh.Format(time.RFC3339) + `"}}`),
		[]byte(`{"owner_summary":{"node":"echo","owners":[`),
		[]byte(`{"owner_summary":{"node":"echo","owners":[{"owner":"macbook/foh","runs":1e9}],"at":"` + fresh.Format(time.RFC3339) + `"}}`),
		append([]byte(`{"owner_summary":{"node":"echo","owners":[],"pad":"`+strings.Repeat("x", 2*maxOwnerWire)), []byte(`","at":"`+fresh.Format(time.RFC3339)+`"}}`)...),
	} {
		n.NotifyMsg(b)
	}
	if s, ok := n.owners.get("delta"); !ok || len(s.Owners) != 1 {
		t.Fatalf("well-formed message not merged: %+v", s)
	}
	if _, ok := n.owners.get("echo"); ok {
		t.Fatal("malformed or oversized message merged")
	}
	// Push/pull: each summary stands alone, and an oversized list is dropped.
	env, _ := json.Marshal(stateEnvelope{Version: 1, Facts: json.RawMessage(`{"v":1}`), Departures: map[string]time.Time{}, Owners: []ownerWire{
		{"foxtrot", OwnerSummary{Owners: []OwnerCount{{"mini/foh-a", 0, 1}}, At: fresh}},
		{"golf", OwnerSummary{Owners: []OwnerCount{{"mini/foh-a", -1, 1}}, At: fresh}},
	}})
	n.MergeRemoteState(env, false)
	if _, ok := n.owners.get("foxtrot"); !ok {
		t.Fatal("valid push/pull summary not merged")
	}
	if _, ok := n.owners.get("golf"); ok {
		t.Fatal("invalid push/pull summary merged")
	}
	var flood []ownerWire
	for i := range maxOwnerNodes + 1 {
		flood = append(flood, ownerWire{fmt.Sprintf("n%d", i), OwnerSummary{Owners: []OwnerCount{}, At: fresh}})
	}
	env, _ = json.Marshal(stateEnvelope{Version: 1, Facts: json.RawMessage(`{"v":1}`), Owners: flood})
	n.MergeRemoteState(env, false)
	if _, ok := n.owners.get("n0"); ok {
		t.Fatal("oversized owner list merged")
	}
}

func TestOwnerTableBoundsNodes(t *testing.T) {
	now := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	tab := newOwnerTable("alpha")
	tab.now = func() time.Time { return now }
	for i := range maxOwnerNodes {
		if e := tab.accept(ownerWire{fmt.Sprintf("n%02d", i), OwnerSummary{Owners: []OwnerCount{}, At: now.Add(-time.Duration(maxOwnerNodes-i) * time.Second)}}, false); e != nil {
			t.Fatal(e)
		}
	}
	// Full: a newer node evicts the oldest; an older one is refused.
	if e := tab.accept(ownerWire{"new", OwnerSummary{Owners: []OwnerCount{}, At: now}}, false); e != nil {
		t.Fatal(e)
	}
	if _, ok := tab.get("n00"); ok {
		t.Fatal("oldest not evicted")
	}
	if e := tab.accept(ownerWire{"ancient", OwnerSummary{Owners: []OwnerCount{}, At: now.Add(-time.Hour)}}, false); e == nil {
		t.Fatal("older summary evicted a newer one")
	}
	if len(tab.byNode) != maxOwnerNodes {
		t.Fatalf("%d nodes kept", len(tab.byNode))
	}
	// Summaries past retention are pruned.
	now = now.Add(ownersRetain + time.Hour)
	if _, ok := tab.get("new"); ok || len(tab.byNode) != 0 {
		t.Fatalf("retention not pruned: %d", len(tab.byNode))
	}
}

func TestOwnersStaleShownNotDropped(t *testing.T) {
	n := node(t, "alpha", nil, nil)
	now := time.Now().UTC()
	for name, age := range map[string]time.Duration{"fresh": 5 * time.Second, "old": ActivityStale + time.Minute} {
		meta, _ := json.Marshal(LocalFacts(name, true, 1))
		p := &memberlist.Node{Name: name, Addr: net.ParseIP("127.0.0.9"), Port: 7946, Meta: meta}
		n.NotifyJoin(p)
		if e := n.owners.accept(ownerWire{name, OwnerSummary{Owners: []OwnerCount{{"macbook/foh-kit-15", 1, 0}}, At: now.Add(-age).Truncate(time.Second)}}, false); e != nil {
			t.Fatal(e)
		}
	}
	seen := map[string]Member{}
	for _, m := range n.Members() {
		seen[m.Name] = m
	}
	if m := seen["fresh"]; m.OwnersStale == nil || *m.OwnersStale || len(m.Owners) != 1 {
		t.Fatalf("fresh %+v", m)
	}
	if m := seen["old"]; m.OwnersStale == nil || !*m.OwnersStale || len(m.Owners) != 1 || m.Owners[0].Runs != 1 {
		t.Fatalf("stale summary must still be shown: %+v", m)
	}
	out, _ := json.Marshal(seen["fresh"])
	if !strings.Contains(string(out), `"owners_stale":false`) {
		t.Fatalf("fresh member JSON must say owners_stale false: %s", out)
	}
}

// The gossiped payload carries owner addresses, counts and times only.
func TestOwnerPayloadCarriesNoLocalData(t *testing.T) {
	// Paths, URLs and env assignments can never be owner addresses. (That a
	// run's repo, branch and env never become owners at all is tested where
	// dispatch collects the counts.)
	secrets := []string{"/home/hev/workspace/kit", "HEVLAYER_API_KEY=sk-live-123", "op://vault/item", `C:\Users\hev\kit`, "~/.hev/orders"}
	in := []OwnerCount{{Owner: "macbook/foh-kit-15", Runs: 1}}
	for _, s := range secrets {
		in = append(in, OwnerCount{Owner: s, Runs: 1}, OwnerCount{Owner: "macbook/" + s, Runs: 1})
	}
	s := NewOwnerSummary(in, time.Now())
	n := node(t, "alpha", nil, nil)
	if e := n.SetOwners(s); e != nil {
		t.Fatal(e)
	}
	msg, _ := json.Marshal(ownerMessage{&ownerWire{"alpha", s}})
	for _, b := range [][]byte{msg, n.LocalState(false)} {
		for _, secret := range secrets {
			if strings.Contains(string(b), secret) {
				t.Fatalf("payload carries %q: %s", secret, b)
			}
		}
		if !strings.Contains(string(b), "macbook/foh-kit-15") {
			t.Fatalf("payload lost the owner: %s", b)
		}
	}
	var keys map[string]any
	_ = json.Unmarshal(msg, &keys)
	w := keys["owner_summary"].(map[string]any)
	for k := range w {
		if k != "node" && k != "owners" && k != "at" && k != "truncated" {
			t.Fatalf("unexpected payload key %q", k)
		}
	}
	for _, o := range w["owners"].([]any) {
		for k := range o.(map[string]any) {
			if k != "owner" && k != "runs" && k != "orchestrators" {
				t.Fatalf("unexpected owner key %q", k)
			}
		}
	}
}

// Summaries reach every member: by reliable send to the members alive at
// publish time, and through push/pull to a member that joins later. Member
// metadata does not carry them.
func TestOwnersGossipAcrossMembers(t *testing.T) {
	a := node(t, "alpha", nil, nil)
	b := node(t, "bravo", []string{a.Address()}, nil)
	eventually(t, 5*time.Second, "two alive", func() bool { return allAlive([]*Node{a, b}, 2) })
	at := time.Now().UTC().Truncate(time.Second)
	if e := b.SetOwners(NewOwnerSummary([]OwnerCount{{"macbook/foh-kit-15", 2, 1}, {"macbook/foh-hev", 1, 0}}, at)); e != nil {
		t.Fatal(e)
	}
	if e := a.SetOwners(NewOwnerSummary(nil, at)); e != nil {
		t.Fatal(e)
	}
	owners := func(n *Node, name string) *Member {
		for _, m := range n.Members() {
			if m.Name == name && m.Owners != nil {
				return &m
			}
		}
		return nil
	}
	eventually(t, 5*time.Second, "bravo owners reach alpha", func() bool { return owners(a, "bravo") != nil })
	got := owners(a, "bravo")
	if want := []OwnerCount{{"macbook/foh-kit-15", 2, 1}, {"macbook/foh-hev", 1, 0}}; !reflect.DeepEqual(got.Owners, want) || !got.OwnersAt.Equal(at) || *got.OwnersStale {
		t.Fatalf("alpha sees bravo %+v", got)
	}
	if strings.Contains(string(a.NodeMeta(memberlist.MetaMaxSize)), "owner") || strings.Contains(string(b.NodeMeta(memberlist.MetaMaxSize)), "owner") {
		t.Fatal("owners leaked into member metadata")
	}
	c := node(t, "charlie", []string{a.Address()}, nil)
	eventually(t, 5*time.Second, "three alive", func() bool { return allAlive([]*Node{a, b, c}, 3) })
	eventually(t, 5*time.Second, "charlie catches up by push/pull", func() bool {
		m, self := owners(c, "bravo"), owners(c, "alpha")
		return m != nil && len(m.Owners) == 2 && self != nil && len(self.Owners) == 0
	})
	// Alpha's empty list is kept as [] in JSON; charlie, which published
	// nothing, leaves owners out.
	for _, m := range a.Members() {
		out, _ := json.Marshal(m)
		switch m.Name {
		case "alpha":
			if !strings.Contains(string(out), `"owners":[]`) {
				t.Fatalf("alpha JSON %s", out)
			}
		case "charlie":
			if strings.Contains(string(out), "owners") {
				t.Fatalf("charlie JSON %s", out)
			}
		case "bravo":
			t.Logf("bravo member JSON: %s", out)
		}
	}
}
