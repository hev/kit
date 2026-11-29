// Package followthrough implements the bounded follow-through policy for dispatch runs.
package followthrough

import (
	"context"
	"fmt"
	"strings"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hostlabel"
)

type Run struct {
	Host  string `json:"host"`
	Name  string `json:"name"`
	Repo  string `json:"repo"`
	Model string `json:"model"`
}
type Plan struct {
	Name      string `json:"name"`
	Reply     string `json:"reply"`
	Authority string `json:"authority"`
	Runs      []Run  `json:"runs"`
}
type Evidence struct {
	Abandoned bool   `json:"abandoned,omitempty"`
	Head      string `json:"head"`
	Reviewed  bool   `json:"reviewed"`
	Verified  bool   `json:"verified"`
	Findings  string `json:"findings,omitempty"`
	Amend     string `json:"amend,omitempty"`
}
type PR struct {
	Head   string `json:"headRefOid"`
	State  string `json:"state"`
	Checks []struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		State      string `json:"state"`
	} `json:"statusCheckRollup"`
}

func (p PR) Green() bool {
	if p.Head == "" || len(p.Checks) == 0 {
		return false
	}
	for _, c := range p.Checks {
		if !((c.Status == "COMPLETED" && c.Conclusion == "SUCCESS") || c.State == "SUCCESS") {
			return false
		}
	}
	return true
}

// MatchesReply reports whether a run's reply address belongs to ownAddress.
// A bare session name (no host prefix) matches ownAddress's session name so
// runs dispatched with `reply: foh-kit-6` are still found by `macbook/foh-kit-6`.
func MatchesReply(rowReply, ownAddress string) bool {
	if hostlabel.SameAddress(rowReply, ownAddress) {
		return true
	}
	if rowReply == "" || strings.Contains(rowReply, "/") {
		return false
	}
	_, session, ok := strings.Cut(ownAddress, "/")
	return ok && session == rowReply
}

// open reports whether row is a run this session can still follow.
func open(row dispatch.Row, reply string) bool {
	return MatchesReply(row.Reply, reply) && !terminal(row) && row.Until != FollowUntil
}

func terminal(row dispatch.Row) bool {
	return row.State == "merged" || row.State == "abandoned" || row.State == dispatch.StateClosed
}

// FollowUntil marks a follow-through orchestrator row in an inventory.
const FollowUntil = "all followed runs merged or abandoned"

// Collect snapshots every open run for reply. Every host in inv must have
// answered; use CollectScoped to tolerate unrelated discovery hosts.
func Collect(inv map[string]dispatch.Response, reply string) ([]Run, error) {
	rows, err := dispatch.SelectInventoryEvidence(inv, func(row dispatch.Row) bool { return open(row, reply) })
	if err != nil {
		return nil, err
	}
	var runs []Run
	for _, r := range rows {
		runs = append(runs, Run{r.Host, r.Row.Name, r.Row.Repo, r.Row.Model})
	}
	return runs, nil
}

// Scope says which inventory hosts must answer and, optionally, which runs
// the snapshot follows. Hosts not in Required are best-effort discovery hosts.
type Scope struct {
	Required map[string]bool
	Runs     []Run // explicit Host/Name targets; empty means every open run
}

// CollectScoped snapshots the open runs for reply within scope. It fails
// closed when a required host did not answer or a named run is missing,
// belongs to another session or is already settled. Unreachable discovery
// hosts are dropped and returned in skipped (sorted) so the caller can warn.
// Errors name hosts and runs only, never the transport error text, which can
// carry addresses or local paths.
func CollectScoped(inv map[string]dispatch.Response, reply string, scope Scope) (runs []Run, skipped []string, err error) {
	answered := map[string]dispatch.Response{}
	for _, host := range dispatch.SortedHosts(inv) {
		r := inv[host]
		if r.Error == "" {
			answered[host] = r
			continue
		}
		if scope.Required[host] {
			return nil, nil, fmt.Errorf("cannot snapshot %s: required host is unreachable", host)
		}
		skipped = append(skipped, host)
	}
	for host := range scope.Required {
		if _, ok := inv[host]; !ok {
			return nil, nil, fmt.Errorf("cannot snapshot %s: required host was not queried", host)
		}
	}
	if len(scope.Runs) == 0 {
		runs, err = Collect(answered, reply)
		return runs, skipped, err
	}
	seen := map[string]bool{}
	for _, target := range scope.Runs {
		id := target.Host + "/" + target.Name
		if seen[id] {
			continue
		}
		seen[id] = true
		r, ok := answered[target.Host]
		if !ok {
			return nil, nil, fmt.Errorf("cannot snapshot %s: host is not available", target.Host)
		}
		var row *dispatch.Row
		for i := range r.Rows {
			if r.Rows[i].Name == target.Name {
				row = &r.Rows[i]
				break
			}
		}
		switch {
		case row == nil:
			return nil, nil, fmt.Errorf("run %s not found", id)
		case row.Until == FollowUntil:
			return nil, nil, fmt.Errorf("run %s is a follow-through orchestrator", id)
		case !MatchesReply(row.Reply, reply):
			return nil, nil, fmt.Errorf("run %s does not reply to %s", id, reply)
		case terminal(*row):
			return nil, nil, fmt.Errorf("run %s is already %s", id, row.State)
		}
		runs = append(runs, Run{target.Host, row.Name, row.Repo, row.Model})
	}
	return runs, skipped, nil
}

// Driver keeps policy independent of transports and makes round ordering testable.
type Driver interface {
	Inbox(context.Context) error
	Inspect(context.Context, Run) (dispatch.Row, PR, error)
	Amend(context.Context, Run, string) error
	Merge(context.Context, Run, string, string) error
	Report(context.Context, string) error
}

func Round(ctx context.Context, p Plan, evidence map[string]Evidence, d Driver) (bool, error) {
	if p.Authority != "review" && p.Authority != "merge-on-green" {
		return false, fmt.Errorf("invalid authority")
	}
	if err := d.Inbox(ctx); err != nil {
		return false, err
	}
	all := true
	for _, r := range p.Runs {
		ev := evidence[r.Host+"/"+r.Name]
		if ev.Abandoned {
			if err := d.Report(ctx, r.Host+"/"+r.Name+": closed (explicitly abandoned)"); err != nil {
				return false, err
			}
			continue
		}
		row, pr, err := d.Inspect(ctx, r)
		line := r.Host + "/" + r.Name + ": "
		if err != nil {
			all = false
			line += "[needs you] " + err.Error()
		} else if row.State == dispatch.StateClosed {
			// Closed by a person: finished elsewhere or superseded.
			line += "closed"
			if row.ClosedReason != "" {
				line += " (" + row.ClosedReason + ")"
			}
		} else if pr.State == "MERGED" || row.State == "abandoned" {
			line += "closed"
		} else {
			all = false
			head := pr.Head
			if row.PR == "" {
				head = row.Head
			}
			switch {
			case row.State == "queued":
				line += "queued; waiting for receiver capacity"
			case row.State == "running":
				line += "running"
			case ev.Amend != "" && (head == "" || ev.Head != head):
				line += "awaiting review of head " + head
			case ev.Amend != "":
				if err = d.Amend(ctx, r, ev.Amend); err != nil {
					line += "[needs you] amend failed: " + err.Error()
				} else {
					line += "rework requested via amend"
				}
			case row.PR == "":
				line += "[needs you] no PR"
			case pr.State != "OPEN":
				line += "[needs you] PR is not open"
			case ev.Head != pr.Head || !ev.Reviewed || !ev.Verified:
				line += "awaiting review and independent verification of head " + pr.Head
			case !pr.Green():
				line += "waiting for green CI on head " + pr.Head
			case p.Authority == "merge-on-green":
				if err = d.Merge(ctx, r, row.PR, pr.Head); err != nil {
					line += "[needs you] merge outcome requires inspection: " + err.Error()
				} else {
					line += "merged verified green head"
				}
			default:
				line += "ready; [needs you] review authority requires your merge"
			}
		}
		if err = d.Report(ctx, line); err != nil {
			return false, err
		}
	}
	return all, nil
}
