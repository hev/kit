package dispatch

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/hev/kit/internal/attention"
)

func LocalSender() string { return attention.LocalSender() }

// HandleAs is only called with an identity authenticated from the host-owned
// SSH access record. No field of Request can select the authenticated sender.
func HandleAs(q Request, sender string) (Response, error) {
	if sender == "" {
		return Response{}, fmt.Errorf("authenticated sender required")
	}
	// Notices are keyed by the authenticated sender, never by a request field.
	switch q.Action {
	case "member-notices":
		n, e := PendingMemberNotices(sender)
		return Response{Notices: n}, e
	case "member-notice-ack":
		return Response{}, AckMemberNotices(sender, q.IDs)
	}
	if q.Action == "secrets-summary" {
		return Response{}, fmt.Errorf("permission denied: secrets attribution is an owner action")
	}
	if q.Action == "update" || q.Action == "update-hold" {
		return Response{}, fmt.Errorf("permission denied: updating a host is an owner action; %s is a member here", sender)
	}
	if q.Action == "recover" || q.Action == "recover-status" || q.Action == "recover-hold" || q.Action == "recover-control" {
		return Response{}, fmt.Errorf("permission denied: host recovery is an owner action; %s is a member here", sender)
	}
	if err := authorizeSender(&q, sender); err != nil {
		return Response{}, err
	}
	r, e := Handle(q)
	if q.Action == "list" {
		// A grant cannot inspect other owners' sandbox inventory.
		r.Sandboxes = nil
		r.SandboxSummary = nil
		r.SandboxesRunning = 0
		rows := r.Rows[:0]
		names := []string{}
		for _, row := range r.Rows {
			if row.Sender == sender && row.Kind == "run" && row.Forward == nil && row.Parent == "" {
				rows = append(rows, row)
				names = append(names, row.Name)
			}
		}
		r.Rows, r.Names = rows, names
	}
	return r, e
}

// HandleGrant is HandleAs with the grant's capabilities. Only repository
// admission consults them; every other action keeps HandleAs's rules.
func HandleGrant(q Request, sender string, allow []string) (Response, error) {
	if sender == "" {
		return Response{}, fmt.Errorf("authenticated sender required")
	}
	if q.Action == "admission-add" || q.Action == "admission-remove" || q.Action == "admission-ls" {
		caller := RepoCaller{Sender: sender, Restricted: true, CanAdd: slices.Contains(allow, RepoCapability)}
		// Only the action and URL cross from a restricted request.
		return handleRepos(Request{Action: q.Action, URL: q.URL}, caller)
	}
	return HandleAs(q, sender)
}

func authorizeSender(q *Request, sender string) error {
	if q.Orchestrator != "" || q.Meta.Parent != "" || q.Meta.Forward != nil || q.Meta.Imported || q.Meta.ParentHostName != "" || q.Meta.ParentHost.SSH != "" {
		return fmt.Errorf("teammate dispatch cannot delegate or forward")
	}
	q.FromValidation = false
	q.Cap = 0
	q.AdmissionOnly = false
	q.ReserveClass, q.ClassToken = false, ""
	q.Transfer = nil
	q.ValidationRecord = ValidationRecord{}
	if q.Resolve != "" {
		// Resolving relaunches the run, which teammates cannot do.
		return fmt.Errorf("teammate dispatch cannot resolve decisions; ask the owner")
	}
	switch q.Action {
	case "start":
		if q.Order != "" {
			order, err := Parse(q.Order)
			if err != nil {
				return err
			}
			if order.Validation == "browser" {
				return fmt.Errorf("teammate dispatch cannot request validation; ask the owner")
			}
		}
		// Discard all client launch authority; target admission and launch resolution
		// still decide repository, harness, environment and workspace.
		cfg, e := targetPolicy()
		if e != nil {
			return e
		}
		hostname, _ := os.Hostname()
		host := legacyTargetHost(cfg.Hosts, hostname)
		if host == "" {
			host = hostname
		}
		// The teammate's trace context is provenance, not launch authority.
		trace := q.Meta
		q.Meta = Meta{Order: Order{Name: q.Name, Host: host}, SandboxRequested: trace.SandboxRequested, Sender: sender, RequestedBy: sender, TraceID: trace.TraceID, ParentSpanID: trace.ParentSpanID, Asks: trace.Asks, Untraced: trace.Untraced}
		q.Workspace = ""
		return nil
	case "list":
		return nil
	case "steer":
		// A teammate may steer its own run, but not redirect it: that reworks.
		if q.Level == "redirect" {
			return fmt.Errorf("teammate dispatch cannot redirect; ask the owner")
		}
		if !ValidName(q.Name) {
			return fmt.Errorf("invalid name")
		}
		var m Meta
		if readJSON(filepath.Join(Root(), q.Name, "meta.json"), &m) != nil || m.Sender != sender || m.Forward != nil || m.Parent != "" {
			return fmt.Errorf("permission denied: run is not owned by %s", sender)
		}
		// Steering an ended run reworks it, which teammates cannot do.
		if live, err := liveNames(); err != nil || !live[q.Name] {
			return fmt.Errorf("teammate steering needs a running run; %s has ended", q.Name)
		}
		return nil
	case "say", "peer-send", "logs", "show", "stop", "review-fetch", "close":
		if !ValidName(q.Name) {
			return fmt.Errorf("invalid name")
		}
		var m Meta
		if readJSON(filepath.Join(Root(), q.Name, "meta.json"), &m) != nil || m.Sender != sender || m.Forward != nil || m.Parent != "" {
			return fmt.Errorf("permission denied: run is not owned by %s", sender)
		}
		if q.Action == "say" {
			q.Action = "peer-send"
		}
		if q.Action == "close" {
			// A teammate closes as itself, never as a sender the request names.
			q.Meta = Meta{Sender: sender}
		}
		return nil
	default:
		return fmt.Errorf("permission denied: action %s is unavailable to teammates", q.Action)
	}
}

// SenderAttribution uses the same worktree boundary as order attribution.
func SenderAttribution(cwd string) string {
	name := attributionName(cwd)
	if name == "" {
		return ""
	}
	var m Meta
	if readJSON(filepath.Join(Root(), name, "meta.json"), &m) == nil {
		return m.Sender
	}
	return ""
}

// requester keeps older metadata useful while new starts always persist both fields.
func requester(m Meta) string {
	if m.RequestedBy != "" {
		return m.RequestedBy
	}
	return m.Sender
}
func requestedPrompt(prompt string, m Meta) string {
	if name := requester(m); name != "" {
		return prompt + " Requested by " + name + " (recorded in ../meta.json as requested_by). When opening a PR, include Requested by " + name + " in its description."
	}
	return prompt
}
