package dispatch

import (
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/hev/kit/internal/hostlabel"
)

// OwnerCount is how much open work on this node reports to one owner, the
// HOST/SESSION a run's or orchestrator's reply resolves to.
type OwnerCount struct {
	Owner         string
	Runs          int
	Orchestrators int
}

// OwnerAddress normalizes a reply to HOST/SESSION. A bare session is on
// defaultHost (the machine that sent the order); Mac host aliases fold as
// hostlabel.Address folds them, so macbook/foh-1 and Adams-MacBook-Air/foh-1
// are one owner. It returns "" for an empty reply or one it cannot resolve.
func OwnerAddress(reply, defaultHost string) string {
	reply = strings.TrimSpace(reply)
	if reply == "" {
		return ""
	}
	host, session, ok := strings.Cut(reply, "/")
	if !ok {
		host, session = defaultHost, reply
	}
	host, session = strings.TrimSpace(host), strings.TrimSpace(session)
	if host == "" || session == "" {
		return ""
	}
	return hostlabel.Address(host + "/" + session)
}

// OwnerRunRow reports whether a dispatch ls row is open work executing on
// this node that still reports to its owner: running, halting, queued,
// blocked or waiting on review or a decision. Done, closed, failed, halted,
// forwarded and imported rows are not.
func OwnerRunRow(r Row) bool {
	if r.Kind != "run" || r.Forward != nil || r.Imported {
		return false
	}
	switch r.State {
	case "running", "halting", "queued", "blocked", "needs-review":
		return true
	}
	return false
}

// runOwnerHost is the machine that sent a run's order: the root ask's
// caller, else this host (where its notices are sent from).
func runOwnerHost(m Meta, self string) string {
	if a := RootAsk(m); a != nil && a.Caller.Host != "" {
		return hostlabel.Canonical(a.Caller.Host)
	}
	return self
}

// LocalOwners counts the open runs (OwnerRunRow) and live orchestrators on
// this node per owner, from the same state hev dispatch ls reads. Like
// LocalActivity it makes no forwarded-host RPC and takes no lock. Work with
// no reply is left out. Rows are sorted by owner.
func LocalOwners() ([]OwnerCount, error) {
	self := notificationHost()
	counts := map[string]*OwnerCount{}
	add := func(owner string, runs, orchestrators int) {
		if owner == "" {
			return
		}
		c := counts[owner]
		if c == nil {
			c = &OwnerCount{Owner: owner}
			counts[owner] = c
		}
		c.Runs += runs
		c.Orchestrators += orchestrators
	}
	live, e := liveNames()
	if e != nil {
		return nil, e
	}
	if e = addReservations(live); e != nil && !os.IsNotExist(e) {
		return nil, e
	}
	dirs, e := os.ReadDir(Root())
	if e != nil && !os.IsNotExist(e) {
		return nil, e
	}
	seen := map[string]bool{}
	for _, d := range dirs {
		if !d.IsDir() || !ValidName(d.Name()) || orchestratorStateDir(d.Name()) {
			continue
		}
		dir := filepath.Join(Root(), d.Name())
		var m Meta
		if readJSON(filepath.Join(dir, "meta.json"), &m) != nil {
			continue
		}
		var result Result
		var rp *Result
		if readJSON(filepath.Join(dir, "result.json"), &result) == nil {
			rp = &result
		}
		seen[d.Name()] = true
		if OwnerRunRow(Row{Kind: "run", Meta: m, State: State(rp, live[d.Name()])}) {
			add(OwnerAddress(m.Reply, runOwnerHost(m, self)), 1, 0)
		}
	}
	entries, e := queueEntries()
	if e != nil {
		return nil, e
	}
	for _, q := range entries {
		m := q.Request.Meta
		if seen[q.Request.Name] || !OwnerRunRow(Row{Kind: "run", Meta: m, State: "queued"}) {
			continue
		}
		add(OwnerAddress(m.Reply, runOwnerHost(m, self)), 1, 0)
	}
	orchs, e := ListOrchestrators()
	if e != nil {
		return nil, e
	}
	for _, st := range orchs {
		if !liveOwnerOrchestrator(st) {
			continue
		}
		spec, err := LoadOrchestrator(st.Name)
		reply := st.Reply
		if err == nil {
			reply = spec.Reply
		}
		add(OwnerAddress(reply, noticeHost(spec)), 0, 1)
	}
	out := make([]OwnerCount, 0, len(counts))
	for _, c := range counts {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Owner < out[j].Owner })
	return out, nil
}

// liveOwnerOrchestrator is an orchestrator LiveOrchestrators counts (its
// supervisor is live) that has not stopped, completed or handed off.
func liveOwnerOrchestrator(st OrchestratorState) bool {
	switch st.State {
	case "stopped", "complete", "handed-off", "broken":
		return false
	}
	return ValidName(st.Name) && orchestratorStateDir("orch-"+st.Name) && supervisorLive(OrchestratorDir(st.Name))
}
