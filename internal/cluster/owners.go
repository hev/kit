package cluster

import (
	"encoding/json"
	"errors"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/memberlist"
)

// Owner summaries travel outside member metadata, which is near
// memberlist.MetaMaxSize already. Each node sends its own summary straight
// to every alive member over memberlist's encrypted reliable (TCP) channel
// at the ActivityRefresh cadence, and every node carries the summaries it
// knows in its push/pull state so a member that joins or missed a send
// catches up. Readers (hev cluster ls) ask local hevd only.
const (
	// MaxOwners bounds one node's summary; the largest owners are kept.
	MaxOwners = 64
	// MaxOwnerLen bounds an owner address; longer ones are dropped.
	MaxOwnerLen = 128
	// maxOwnerNodes bounds the summaries a node keeps, like the member table.
	maxOwnerNodes = 64
	// maxOwnerWire bounds one encoded summary.
	maxOwnerWire = 16 << 10
	// ownersRetain is how long a summary is kept after its last refresh.
	ownersRetain = 24 * time.Hour
	ownersSkew   = time.Minute
)

// OwnerCount is the open work on one node that reports to one owner.
type OwnerCount struct {
	Owner         string `json:"owner"`
	Runs          int    `json:"runs"`
	Orchestrators int    `json:"orchestrators"`
}

// OwnerSummary is one node's per-owner counts. It carries owner addresses,
// counts and a timestamp only: never repo paths, branches or environment.
type OwnerSummary struct {
	Owners    []OwnerCount `json:"owners"`
	Truncated bool         `json:"truncated,omitempty"`
	At        time.Time    `json:"at"`
}

// ownerWire is a summary named by the node it describes.
type ownerWire struct {
	Node string `json:"node"`
	OwnerSummary
}

// ownerMessage is the reliable-send envelope. Older builds decode it as a
// counter delta without a version and reject it, so it is harmless to them.
type ownerMessage struct {
	OwnerSummary *ownerWire `json:"owner_summary"`
}

// validOwner accepts HOST/SESSION peers addresses only: two non-empty parts
// of letters, digits, '.', '_' and '-', neither starting with '-' nor a dot
// path. Paths, URLs, spaces and control characters cannot pass.
func validOwner(s string) bool {
	if len(s) > MaxOwnerLen {
		return false
	}
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return false
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." || p[0] == '-' {
			return false
		}
		for _, r := range p {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
				return false
			}
		}
	}
	return true
}

func ownerTotal(c OwnerCount) int { return c.Runs + c.Orchestrators }

func sortOwners(cs []OwnerCount) {
	sort.Slice(cs, func(i, j int) bool {
		if a, b := ownerTotal(cs[i]), ownerTotal(cs[j]); a != b {
			return a > b
		}
		return cs[i].Owner < cs[j].Owner
	})
}

// NewOwnerSummary builds this node's summary: duplicate owners are summed,
// invalid or over-long owners and empty counts are dropped, and at most
// MaxOwners are kept, largest first, with Truncated set when more existed.
func NewOwnerSummary(counts []OwnerCount, at time.Time) OwnerSummary {
	sum := map[string]*OwnerCount{}
	for _, c := range counts {
		if !validOwner(c.Owner) || c.Runs < 0 || c.Orchestrators < 0 {
			continue
		}
		s := sum[c.Owner]
		if s == nil {
			s = &OwnerCount{Owner: c.Owner}
			sum[c.Owner] = s
		}
		s.Runs = min(s.Runs+c.Runs, maxActivityCount)
		s.Orchestrators = min(s.Orchestrators+c.Orchestrators, maxActivityCount)
	}
	out := OwnerSummary{Owners: []OwnerCount{}, At: at.UTC().Truncate(time.Second)}
	for _, s := range sum {
		if ownerTotal(*s) > 0 {
			out.Owners = append(out.Owners, *s)
		}
	}
	sortOwners(out.Owners)
	if len(out.Owners) > MaxOwners {
		out.Owners, out.Truncated = out.Owners[:MaxOwners], true
	}
	return out
}

// valid checks a summary as a receiver must: bounded, every owner a valid
// unique address with sane counts, and a plausible timestamp.
func (s OwnerSummary) valid(now time.Time) bool {
	if s.Owners == nil || len(s.Owners) > MaxOwners || s.At.IsZero() || s.At.Year() < 2000 || s.At.Year() > 9999 || s.At.After(now.Add(ownersSkew)) {
		return false
	}
	seen := map[string]bool{}
	for _, c := range s.Owners {
		if !validOwner(c.Owner) || seen[c.Owner] || c.Runs < 0 || c.Orchestrators < 0 || c.Runs > maxActivityCount || c.Orchestrators > maxActivityCount || ownerTotal(c) == 0 {
			return false
		}
		seen[c.Owner] = true
	}
	b, _ := json.Marshal(s)
	return len(b) <= maxOwnerWire
}

func (s OwnerSummary) clone() OwnerSummary {
	s.Owners = append([]OwnerCount{}, s.Owners...)
	return s
}

// ownerTable holds the newest summary per node.
type ownerTable struct {
	mu     sync.Mutex
	self   string
	now    func() time.Time
	byNode map[string]OwnerSummary
}

func newOwnerTable(self string) *ownerTable {
	return &ownerTable{self: self, now: time.Now, byNode: map[string]OwnerSummary{}}
}

func (t *ownerTable) pruneLocked(now time.Time) {
	for n, s := range t.byNode {
		if s.At.Before(now.Add(-ownersRetain)) {
			delete(t.byNode, n)
		}
	}
}

// accept merges one summary, newest wins. A malformed, oversized or
// implausible summary is rejected whole. Summaries about this node from
// others are ignored: this node is the authority on itself.
func (t *ownerTable) accept(w ownerWire, local bool) error {
	now := t.now()
	if !identifier(w.Node) || !w.valid(now) {
		return ErrBound
	}
	if !local && w.Node == t.self {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	if w.At.Before(now.Add(-ownersRetain)) {
		return nil
	}
	old, ok := t.byNode[w.Node]
	if ok && !w.At.After(old.At) && !(local && w.At.Equal(old.At)) {
		return nil
	}
	if !ok && len(t.byNode) >= maxOwnerNodes {
		oldest := ""
		for n, s := range t.byNode {
			if n != t.self && (oldest == "" || s.At.Before(t.byNode[oldest].At)) {
				oldest = n
			}
		}
		if oldest == "" || !t.byNode[oldest].At.Before(w.At) {
			return ErrBound
		}
		delete(t.byNode, oldest)
	}
	t.byNode[w.Node] = w.OwnerSummary.clone()
	return nil
}

func (t *ownerTable) get(node string) (OwnerSummary, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(t.now())
	s, ok := t.byNode[node]
	if !ok {
		return OwnerSummary{}, false
	}
	return s.clone(), true
}

// wire lists known summaries for push/pull, this node's first and then the
// newest, stopping before budget bytes.
func (t *ownerTable) wire(budget int) []ownerWire {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(t.now())
	all := make([]ownerWire, 0, len(t.byNode))
	for n, s := range t.byNode {
		all = append(all, ownerWire{n, s.clone()})
	}
	sort.Slice(all, func(i, j int) bool {
		if (all[i].Node == t.self) != (all[j].Node == t.self) {
			return all[i].Node == t.self
		}
		return all[i].At.After(all[j].At)
	})
	out := []ownerWire{}
	for _, w := range all {
		b, _ := json.Marshal(w)
		if budget -= len(b) + 1; budget < 0 {
			break
		}
		out = append(out, w)
	}
	return out
}

// mergeOwnerList merges a push/pull list. Each summary stands alone: a bad
// one is rejected without dropping the good ones beside it.
func (t *ownerTable) mergeList(ws []ownerWire) {
	if len(ws) > maxOwnerNodes {
		return
	}
	for _, w := range ws {
		_ = t.accept(w, false)
	}
}

// decodeOwnerMessage returns the summary in a reliable owner message.
func decodeOwnerMessage(b []byte) (*ownerWire, bool) {
	if len(b) > maxOwnerWire+256 || !strings.HasPrefix(string(b), `{"owner_summary":`) {
		return nil, false
	}
	var m ownerMessage
	if json.Unmarshal(b, &m) != nil || m.OwnerSummary == nil {
		return nil, true
	}
	return m.OwnerSummary, true
}

// SetOwners records this node's owner summary and sends it to every alive
// member. Sends run in parallel, each bounded by the transport's TCP
// timeout; a member that misses one catches up through push/pull.
func (n *Node) SetOwners(s OwnerSummary) error {
	w := ownerWire{n.cfg.Name, s.clone()}
	w.At = w.At.UTC().Truncate(time.Second)
	if e := n.owners.accept(w, true); e != nil {
		return e
	}
	body, _ := json.Marshal(ownerMessage{&w})
	n.life.Lock()
	defer n.life.Unlock()
	n.mu.Lock()
	closed, paused := n.closed, n.paused
	n.mu.Unlock()
	if closed || paused {
		return errors.New("cluster not joined")
	}
	var sends sync.WaitGroup
	for _, m := range n.Members() {
		if m.Self || m.State != "alive" {
			continue
		}
		host, port, e := net.SplitHostPort(m.Address)
		if e != nil {
			continue
		}
		p, _ := strconv.Atoi(port)
		peer := &memberlist.Node{Name: m.Name, Addr: net.ParseIP(host), Port: uint16(p)}
		sends.Add(1)
		go func() { defer sends.Done(); _ = n.ml.SendReliable(peer, body) }()
	}
	sends.Wait()
	return nil
}

// withOwners fills a member's owner fields from the table; a member with no
// summary keeps them empty, so its JSON leaves owners out.
func (n *Node) withOwners(m *Member, now time.Time) {
	s, ok := n.owners.get(m.Name)
	if !ok {
		return
	}
	stale := now.Sub(s.At) > ActivityStale
	m.Owners, m.OwnersAt, m.OwnersStale, m.OwnersTruncated = s.Owners, s.At, &stale, s.Truncated
}
