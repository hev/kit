package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hev/kit/internal/attention"
	"github.com/hev/kit/internal/dispatchtag"
	"github.com/hev/kit/internal/hostlabel"
	"github.com/hev/kit/internal/reviewnotes"
	"github.com/hev/kit/internal/sandbox"
	"github.com/hev/kit/internal/secrets"
	"github.com/hev/kit/internal/steer"
	"github.com/hev/kit/internal/trace"
	"github.com/hev/kit/internal/update"
	"github.com/hev/kit/internal/version"
	"github.com/hev/kit/internal/workspace"
	"github.com/hev/kit/pkg/kitapi"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var validationNotificationLauncher = launchValidationNotification

var runLauncher = launch

type Request struct {
	// Filter narrows a list on the target (see ListFilter). Older targets
	// ignore it.
	Filter *ListFilter `json:"filter,omitempty"`
	// Journal is a journal request's entry.
	Journal         *JournalEntry `json:"journal,omitempty"`
	MirrorSnapshot  bool          `json:"mirror_snapshot,omitempty"`
	WorkspaceName   string        `json:"workspace_name,omitempty"`
	ScopeOwner      *Host         `json:"scope_owner,omitempty"`
	ScopeOwnerLabel string        `json:"scope_owner_label,omitempty"`
	excludeFinished string
	Dequeue         bool `json:"dequeue,omitempty"`
	AdmissionOnly   bool `json:"admission_only,omitempty"`
	// ReserveClass marks a source start's probe of its target: it also
	// admits and reserves a classed order's slot there (see reserveClassSlot).
	ReserveClass bool `json:"reserve_class,omitempty"`
	// ClassToken is the token a ReserveClass probe returned. A start
	// carrying it may release only that reservation, never a later one.
	ClassToken       string           `json:"class_token,omitempty"`
	Orchestrator     string           `json:"orchestrator,omitempty"`
	Transfer         []byte           `json:"transfer,omitempty"`
	FromValidation   bool             `json:"from_validation,omitempty"`
	ValidationRecord ValidationRecord `json:"validation_record,omitempty"`
	APILocalOnly     bool             `json:"api_local_only,omitempty"`
	APILogLimit      int              `json:"api_log_limit,omitempty"`
	Offset           int64            `json:"offset,omitempty"`
	Action           string           `json:"action"`
	Name             string           `json:"name"`
	Order            string           `json:"order,omitempty"`
	Meta             Meta             `json:"meta"`
	Note             string           `json:"note,omitempty"`
	ExpectedReply    string           `json:"expected_reply,omitempty"` // compare before writing an owner-close note
	// Resolve names the open decision key a say answers with Note.
	Resolve string `json:"resolve,omitempty"`
	// SupersededBy is a close request's replacement run, [HOST/]NAME; Note
	// carries the close reason. Older targets refuse the close action.
	SupersededBy string `json:"superseded_by,omitempty"`
	Cap          int    `json:"cap"`
	Workspace    string `json:"workspace"`
	// URL is the remote an admission-add asks the host to clone and admit, or
	// an admission-remove asks it to stop admitting.
	URL string `json:"url,omitempty"`
	// IDs names the notices an orchestrator-notice-ack acknowledges.
	IDs []string `json:"ids,omitempty"`
	// Caller is who asked for a follow-up action, recorded on a traced run's
	// ask span. Older targets ignore it.
	Caller *Caller `json:"caller,omitempty"`
	// Channel, To and Check are an update request: everything a sender may
	// say about one. Older targets ignore them and refuse the action.
	Channel string `json:"channel,omitempty"`
	To      string `json:"to,omitempty"`
	Check   bool   `json:"check,omitempty"`
	// Round selects an orchestrator round trace for an o-NAME logs request.
	Round int `json:"round,omitempty"`
	// IgnoreHold lets an update request move a host whose automatic updates
	// are held. Older targets have no holds and ignore it.
	IgnoreHold bool `json:"ignore_hold,omitempty"`
	// Hold is an update-hold request: "set" or "release", with HoldFor (a Go
	// duration; empty holds until released) and HoldReason.
	Hold       string `json:"hold,omitempty"`
	HoldFor    string `json:"hold_for,omitempty"`
	HoldReason string `json:"hold_reason,omitempty"`
	// Level and HaltTimeout are a steer request (RFC 0013).
	Level       string `json:"level,omitempty"`
	HaltTimeout string `json:"halt_timeout,omitempty"`
	// Bundle and Since shape a review-fetch: Bundle asks for a git bundle of
	// the run's branch, holding only commits after Since when it is set.
	Bundle bool   `json:"bundle,omitempty"`
	Since  string `json:"since,omitempty"`
	// DryRun, Disable and Reset shape host-local recovery RPC requests.
	DryRun  bool `json:"dry_run,omitempty"`
	Disable bool `json:"disable,omitempty"`
	Reset   bool `json:"reset,omitempty"`
	// OlderThan and ForceUnmirrored shape a prune request (with DryRun).
	// Older targets refuse the action.
	OlderThan       string `json:"older_than,omitempty"`
	ForceUnmirrored bool   `json:"force_unmirrored,omitempty"`
}
type Row struct {
	Position     int      `json:"position,omitempty"`
	Kind         string   `json:"kind"`
	Orchestrator string   `json:"orchestrator"`
	Head         string   `json:"head_sha,omitempty"`
	Schedule     Schedule `json:"schedule"`
	Error        string   `json:"error,omitempty"`
	Validation   string   `json:"validation,omitempty"`
	Meta
	State string `json:"state"`
	PR    string `json:"pr,omitempty"`
	Trace string `json:"trace,omitempty"`
	// Outcome, Key, Question and Reason copy the run's final marker.
	Outcome  string `json:"outcome,omitempty"`
	Key      string `json:"key,omitempty"`
	Question string `json:"question,omitempty"`
	Reason   string `json:"reason,omitempty"`
	// ClosedAt, ClosedBy, ClosedReason and SupersededBy copy a closed run's
	// disposition (hev dispatch close).
	ClosedAt     time.Time `json:"closed_at,omitzero"`
	ClosedBy     string    `json:"closed_by,omitempty"`
	ClosedReason string    `json:"closed_reason,omitempty"`
	SupersededBy string    `json:"superseded_by,omitempty"`
	// NotifyError is the run's failed completion notification, if any.
	NotifyError string `json:"notify_error,omitempty"`
	// Steer counts the run's steering receipts by state.
	Steer *steer.Counts `json:"steer,omitempty"`
	// Attention reports a Slack notice still retrying or failed here
	// (https://hevkit.com/docs/notify); empty when every post went through.
	Attention string `json:"attention,omitempty"`
	// Recovery summarizes host-local recovery status when non-empty.
	Recovery string `json:"recovery,omitempty"`
}
type Response struct {
	Tag              string                `json:"tag,omitempty"`
	Sandboxes        *sandbox.Inventory    `json:"sandbox_inventory,omitempty"`
	SandboxesRunning int                   `json:"sandboxes_running"`
	SandboxSummary   []sandbox.Active      `json:"sandboxes"`
	Harness          string                `json:"harness,omitempty"`
	Model            string                `json:"model,omitempty"`
	ChoiceProvenance *ChoiceProvenance     `json:"choice_provenance,omitempty"`
	MirroredOrder    *kitapi.MirroredOrder `json:"mirrored_order,omitempty"`
	// Prune answers a prune request.
	Prune *PruneReport `json:"prune,omitempty"`
	// HostMirrored says the target's own hevd publishes this workspace's
	// orders to the hosted service, so the sender starts no watcher.
	HostMirrored bool `json:"host_mirrored,omitempty"`
	// Journal is an order's timeline on show: steer, decisions, asks,
	// results, status lines, report summary, rounds and journal entries.
	Journal []kitapi.OrderUpdate `json:"journal,omitempty"`
	// JournalEntry answers a journal request.
	JournalEntry *JournalEntry `json:"journal_entry,omitempty"`
	// SteerID and Delivery answer a steer request.
	SteerID         string                `json:"steer_id,omitempty"`
	Delivery        string                `json:"delivery,omitempty"`
	ScopeRegistered bool                  `json:"scope_registered,omitempty"`
	SecretMeter     *secrets.MeterReading `json:"secret_meter,omitempty"`
	SecretSummary   []secrets.SummaryRow  `json:"secret_summary,omitempty"`
	AttachHost      *Host                 `json:"attach_host,omitempty"`
	LogPath         string                `json:"log_path,omitempty"`
	ImportRefused   bool                  `json:"import_refused,omitempty"`
	History         *History              `json:"history,omitempty"`
	Offset          int64                 `json:"offset,omitempty"`
	Active          bool                  `json:"active,omitempty"`
	Cap             int                   `json:"cap"`
	Free            int                   `json:"free"`
	Reachable       bool                  `json:"reachable"`
	VersionMismatch bool                  `json:"version_mismatch"`
	Names           []string              `json:"names,omitempty"`
	Rows            []Row                 `json:"rows,omitempty"`
	Running         int                   `json:"running"`
	// Orchestrators counts live orchestrator supervisors, follow-through
	// orchestrators included, on list. They are not in Running and take no slot.
	Orchestrators  int               `json:"orchestrators"`
	Files          map[string]string `json:"files,omitempty"`
	Log            string            `json:"log,omitempty"`
	DeliveryStatus string            `json:"delivery_status,omitempty"`
	Message        string            `json:"message,omitempty"`
	Version        string            `json:"version,omitempty"`
	Error          string            `json:"error,omitempty"`
	// FollowNames marks a build that recognizes follow-* orchestrator names.
	// Older builds leave it false and know only expedite-*, so a client
	// starting a follow-through orchestrator on one keeps the old prefix.
	FollowNames bool `json:"follow_names,omitempty"`

	// ClassReserved confirms a ReserveClass probe. A target too old to
	// reserve leaves it false, and the owner refuses rather than bypass.
	ClassReserved bool `json:"class_reserved,omitempty"`
	// ClassToken identifies the reservation this probe made.
	ClassToken string `json:"class_token,omitempty"`
	// Notices are pending orchestrator notices, oldest first.
	Notices []OrchestratorNotice `json:"notices,omitempty"`
	// RepoPolicy answers admission-ls.
	RepoPolicy *RepoPolicy `json:"repo_policy,omitempty"`
	// AskSpan is the follow-up ask span a validation-reserve recorded.
	AskSpan string `json:"ask_span,omitempty"`
	// Channel is the host's update channel, on list. Older hosts omit it.
	Channel string `json:"channel,omitempty"`
	// Update answers an update request.
	Update *update.Report `json:"update,omitempty"`
	// UpdateHold is the host's update hold, on list and update-hold; older
	// hosts omit it. UpdateDeferred says why the host's daemon is deferring
	// a due automatic update, on list.
	UpdateHold     *update.Hold `json:"update_hold,omitempty"`
	UpdateDeferred string       `json:"update_deferred,omitempty"`
	// ChannelLatest and Behind are filled by the sender for `hosts`: the
	// newest build on the host's channel and how far behind it the host is.
	ChannelLatest string `json:"channel_latest,omitempty"`
	Behind        string `json:"behind,omitempty"`
	// ReviewNotes reports the run's review-notes.json on show.
	ReviewNotes []reviewnotes.Status `json:"review_notes,omitempty"`
	// Review answers review-fetch.
	Review *ReviewFetch `json:"review,omitempty"`
	// Adopt answers adopt.
	Adopt *AdoptResult `json:"adopt,omitempty"`
	// Recovery and RecoveryRecord answer host-local recovery RPC actions.
	Recovery       *RecoveryReport `json:"recovery,omitempty"`
	RecoveryRecord *RecoveryRecord `json:"recovery_record,omitempty"`
}

// OrchestratorShowFiles are the state files orchestrate show prints, locally
// and over o-NAME show.
var OrchestratorShowFiles = []string{"spec.md", "checkpoint.md", "state.json", "budget.json", "budget-owner.json", "last-notice.json", "attention.json"}

func orchestratorRPCAction(action string) bool {
	switch action {
	case "say", "peer-send", "stop", "show", "logs", "wake", "pause", "resume", "retire", "adopt":
		return true
	}
	return false
}

func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
func RPC(ctx context.Context, h Host, q Request) (Response, error) {
	if q.WorkspaceName == "" && ctx != nil {
		q.WorkspaceName, _ = ctx.Value(workspaceContextKey{}).(string)
	}
	if q.Action == "start" && q.Meta.WorkspaceName == "" {
		q.Meta.WorkspaceName = q.WorkspaceName
	}

	requestOrchestratorIdentity(&q)
	// Leave default starts wire-compatible. Targets derive the same tag
	// from the order and owner. Only overrides need a new frontmatter key.
	if q.Action == "start" && q.Meta.Tag != "" {
		if err := dispatchtag.CheckTag(q.Meta.Tag); err != nil {
			return Response{}, err
		}
		o, err := Parse(q.Order)
		if err != nil {
			return Response{}, err
		}
		if ResolveTag(o, "", q.Orchestrator) != q.Meta.Tag {
			q.Order, err = taggedOrder(q.Order, q.Meta.Tag)
			if err != nil {
				return Response{}, err
			}
		} else if o.Tag == "" {
			q.Meta.Tag = ""
		}
	}
	if q.Orchestrator != "" && !q.AdmissionOnly && !workerInternal(q) {
		// Pin a live say to inbox-only delivery so a liveness race cannot turn
		// a non-launching message into unreserved rework on the target.
		if q.Action == "say" {
			r, e := rpcTransport(ctx, h, Request{Action: "show", Name: q.Name, Orchestrator: q.Orchestrator})
			if e != nil {
				return r, e
			}
			if r.Active {
				q.Action = "peer-send"
			}
		}
		release, e := reserveOrchestratorOwner(q, h)
		if e != nil {
			return Response{}, e
		}
		defer release()
	}
	if mirrorMutation(q) {
		selected := q.WorkspaceName
		if selected == "" {
			selected = q.Meta.WorkspaceName
		}
		selected = workspaceOfRun(selected)
		signIn, ok := orderMirrorSignIn(selected)
		if ok {
			q.MirrorSnapshot = true
			r, err := rpcTransport(ctx, h, q)
			if r.HostMirrored {
				// The target's own hevd publishes with its own binding.
				return r, err
			}
			if r.MirroredOrder != nil {
				watch := q.Action != "close" && mirrorActive(r.MirroredOrder.State)
				launchOrderMirror(h, selected, r.MirroredOrder, watch, signIn)
			}
			return r, err
		}
	}
	return rpcTransport(ctx, h, q)
}

// changesRun lists the actions after which a run's list row and hosted
// mirror must be refreshed.
func changesRun(action string) bool {
	switch action {
	case "start", "rework", "retry", "amend", "amend-import", "say", "peer-send", "close", "adopt", "stop", "clean",
		"steer", "validation-reserve", "validation-result", "compact", "wake", "pause", "resume", "retire", "journal":
		return true
	}
	return false
}

// Forwarding uses the transport directly: the origin has already reserved its
// owner budget and a forwarded mutation must not reacquire that same lock.
func rpcTransport(ctx context.Context, h Host, q Request) (Response, error) {
	requestOrchestratorIdentity(&q)
	if q.Action == "start" && q.Meta.Sender == "" {
		q.Meta.Sender = LocalSender()
	}
	if q.Action == "close" && q.Meta.Sender == "" {
		q.Meta.Sender = LocalSender()
	}
	if q.Action == "start" && q.Meta.RequestedBy == "" && q.Meta.Parent == "" {
		q.Meta.RequestedBy = inheritedRequester()
	}
	if h.Local {
		return Handle(q)
	}
	var r Response
	via, route, e := hostTransport(h, q)
	if e != nil {
		return r, e
	}
	if via == TransportHEVD {
		r, e = hevdRPC(ctx, h, route, q)
		if !errors.Is(e, errHEVDNotServed) || h.Transport == TransportHEVD {
			return r, e
		}
	}
	ctx, cancel := sshDeadline(ctx, q.Action)
	defer cancel()
	b, e := json.Marshal(q)
	if e != nil {
		return r, e
	}
	verb := "hev dispatch rpc"
	name := q.WorkspaceName
	if name == "" {
		name = q.Meta.WorkspaceName
	}
	if name != "" && name != workspace.Default {
		if !workspace.ValidName(name) {
			return r, fmt.Errorf("invalid workspace name")
		}
		verb = "hev --workspace=" + name + " dispatch rpc"
	}
	remote := RemoteCommand(h, verb)
	c := helperCommand(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "StrictHostKeyChecking=yes", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=1", h.SSH, remote)
	c.WaitDelay = 2 * time.Second
	var errout strings.Builder
	c.Stderr = &errout
	c.Stdin = bytes.NewReader(b)
	out, e := c.Output()
	if e != nil {
		return r, transportError{fmt.Errorf("ssh: %w: %s; for mutations the outcome is unknown: inspect the named run before retrying", e, strings.TrimSpace(errout.String()))}
	}
	if e = json.Unmarshal(out, &r); e != nil {
		return r, transportError{fmt.Errorf("invalid remote response: %w", e)}
	}
	if r.Error != "" {
		return r, remoteError(r)
	}
	return r, nil
}

// remoteError explains a target too old for an order's context recipe. Such a
// target parses orders strictly, so it refuses the context: key before
// admission rather than launching a worker without its context.
func remoteError(r Response) error {
	if r.Error == "unknown key: tag" {
		return fmt.Errorf("target does not support tag overrides; upgrade hev on the target")
	}
	if r.Error == "unknown key: context" || r.Error == "unknown key: context_recipe" {
		v := r.Version
		if v == "" {
			v = "an older version"
		}
		return fmt.Errorf("target hev %s does not support context recipes (%s); upgrade hev on the target before sending an order with a context recipe", v, r.Error)
	}
	return fmt.Errorf("%s", r.Error)
}

// transportError marks an RPC whose remote outcome is unknown. A remote that
// answered with an error is definitive and is returned unwrapped.
type transportError struct{ err error }

func (e transportError) Error() string { return e.err.Error() }
func (e transportError) Unwrap() error { return e.err }

// IsTransportError reports whether an RPC failed before receiving a usable reply.
func IsTransportError(err error) bool {
	var transport transportError
	return errors.As(err, &transport)
}

var errRunExists = errors.New("name already exists")

func Inventory(c Config, host string) map[string]Response { return InventoryWith(c, host, nil) }

// InventoryWith lists hosts with a server-side filter. Targets too old to
// filter return every row; callers keep their own filters. A host whose
// hevd mirrors its orders is remembered as hosted-covered.
func InventoryWith(c Config, host string, filter *ListFilter) map[string]Response {
	out := map[string]Response{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for n, h := range c.Hosts {
		if host != "" && host != n {
			continue
		}
		wg.Add(1)
		go func(n string, h Host) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			r, e := RPC(ctx, h, Request{Action: "list", WorkspaceName: c.SelectedWorkspace.Name, Filter: filter})
			if e != nil {
				r.Error = e.Error()
			}
			if e == nil && r.HostMirrored && !h.Local {
				RememberHostedCoverage(n)
			}
			if e == nil && r.Cap <= 0 {
				r.Cap = h.Cap
				r.Free = max(0, r.Cap-r.Running)
			}
			r.Reachable = e == nil
			r.VersionMismatch = e == nil && r.Version != version.Version
			mu.Lock()
			out[n] = r
			mu.Unlock()
		}(n, h)
	}
	wg.Wait()
	return out
}

// An explicit reservation is a caller mutation and needs validate authority.
// Automatic follow-through and worker callbacks carry no caller.
func workerInternal(q Request) bool {
	return (q.Action == "validation-reserve" && q.Caller == nil) || q.Action == "validation-result"
}

func Handle(q Request) (r Response, handleErr error) {
	r = Response{Version: version.Version, FollowNames: true}
	requestOrchestratorIdentity(&q)
	if action, name := q.Action, q.Name; changesRun(action) && !q.AdmissionOnly {
		// Drop the cached list row and queue host-side mirroring whether or
		// not the action succeeded: a partial failure may still have written.
		defer noteRunChanged(name)
	}
	// Every definitive start rejection, at any step, frees the class slot its
	// probe reserved. A rejection under the start's admission lock releases
	// there; an earlier one takes the lock here. released records either.
	slot := classSlotClaim{Run: q.Name, Orchestrator: q.Orchestrator, Token: q.ClassToken}
	released := false
	if q.Action == "start" {
		defer func() {
			if beforeClassRelease != nil && classRejectionReleases(handleErr) {
				beforeClassRelease()
			}
			if !released {
				releaseRejectedClassSlot(slot, handleErr)
			}
		}()
	}
	name := q.WorkspaceName
	if q.Action == "start" && q.Meta.WorkspaceName != "" {
		name = q.Meta.WorkspaceName
	}
	if q.WorkspaceName != "" && q.Meta.WorkspaceName != "" && q.WorkspaceName != q.Meta.WorkspaceName {
		return r, fmt.Errorf("workspace boundary: request and run workspace disagree")
	}
	if name != "" || q.Action == "start" {
		selected, err := workspace.Named(workspaceOfRun(name))
		if err != nil {
			return r, err
		}
		if err = selected.RequireHost(hostlabel.Self(os.Hostname)); err != nil {
			return r, err
		}
	}
	if workerInternal(q) {
		q.Orchestrator = ""
	}
	if e := admitOrchestrator(q); e != nil {
		return r, e
	}
	if q.Action == "orchestrator-apply" && q.ScopeOwnerLabel != "" {
		if !q.AdmissionOnly || q.ScopeOwner != nil {
			return r, fmt.Errorf("scope owner label requires admission-only apply")
		}
		spec, err := ParseOrchestrator(q.Order)
		if err != nil {
			return r, err
		}
		if q.WorkspaceName != "" && q.WorkspaceName != workspaceOfRun(spec.WorkspaceName) {
			return r, fmt.Errorf("workspace boundary: request and orchestrator workspace disagree")
		}
		if q.Orchestrator != "" {
			if err := admitOrchestratorChild(q.Orchestrator, spec.Name, spec); err != nil {
				return r, err
			}
		}
		_, err = RegisterOrchestratorScopeForOwner(q.Order, q.ScopeOwnerLabel, false)
		r.ScopeRegistered = err == nil
		return r, err
	}
	if q.AdmissionOnly && q.Action == "orchestrator-apply" && q.ScopeOwner != nil {
		_, e := RegisterOrchestratorScope(q.Order, *q.ScopeOwner, false)
		r.ScopeRegistered = e == nil
		return r, e
	}
	if q.AdmissionOnly {
		if q.Action == "start" && ValidName(q.Name) && exists(filepath.Join(Root(), q.Name)) {
			return r, fmt.Errorf("%w: %s", errRunExists, q.Name)
		}
		if q.Action == "start" && q.ReserveClass {
			return reserveClassSlot(q)
		}
		return r, nil
	}
	if q.Action == "steer" {
		return handleSteer(q)
	}
	switch q.Action {
	case "journal":
		if q.Journal == nil {
			return r, fmt.Errorf("journal entry required")
		}
		if !ValidAddress(q.Name) {
			return r, fmt.Errorf("invalid name")
		}
		if orch, ok := strings.CutPrefix(q.Name, "o-"); ok {
			spec, err := LoadOrchestrator(orch)
			if err != nil {
				return r, err
			}
			if err = checkRunWorkspace(q.WorkspaceName, Meta{WorkspaceName: spec.WorkspaceName}); err != nil {
				return r, err
			}
		} else {
			var m Meta
			if readJSON(filepath.Join(Root(), q.Name, "meta.json"), &m) == nil {
				if m.Forward != nil && !q.APILocalOnly {
					ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
					defer cancel()
					return routeRPC(ctx, *m.Forward, q)
				}
				if err := checkRunWorkspace(q.WorkspaceName, m); err != nil {
					return r, err
				}
			}
		}
		e, err := AppendJournal(q.Name, *q.Journal)
		if err == nil {
			r.JournalEntry = &e
			r.Message = "journaled " + q.Name + " (" + e.ID + ")"
		}
		return r, err
	case "mirror-backfill":
		n, err := MirrorBackfill(q.WorkspaceName)
		r.HostMirrored = err == nil && HostMirrors(q.WorkspaceName)
		r.Message = fmt.Sprintf("queued %d orders for host-side mirroring", n)
		return r, err
	}
	// The pull route: list pending owner notices, then acknowledge the ones
	// delivered into the caller's inbox.
	switch q.Action {
	case "orchestrator-owners":
		r.Rows, handleErr = orchestratorOwners(q.WorkspaceName)
		return r, handleErr
	case "orchestrator-notices":
		n, e := PendingOrchestratorNotices(q.Name)
		r.Notices = n
		return r, e
	case "orchestrator-notice-ack":
		return r, AckOrchestratorNotices(q.IDs)
	case "secrets-summary":
		r.SecretSummary, handleErr = secrets.Summary(time.Now())
		r.SecretMeter = secrets.SavedMeter(time.Now())
		return r, handleErr
	case "update":
		// Owner only: restricted keys arrive via HandleGrant, which refuses it.
		u, e := handleUpdate(q)
		u.Version = r.Version
		return u, e
	case "update-hold":
		// Owner only, as update.
		u, e := handleUpdateHold(q)
		u.Version = r.Version
		return u, e
	case "admission-add", "admission-remove", "admission-ls":
		// Unrestricted callers are owners; restricted keys arrive via HandleGrant.
		sender := q.Meta.Sender
		if sender == "" {
			sender = LocalSender()
		}
		return handleRepos(q, RepoCaller{Sender: sender})
	}
	if q.Action == "orchestrator-scope-remove" {
		if !ValidName(q.Name) {
			return r, fmt.Errorf("invalid orchestrator name")
		}
		if !exists(filepath.Join(OrchestratorDir(q.Name), "scope-owner.json")) {
			if !exists(filepath.Join(OrchestratorConfigDir(), q.Name+".md")) && !exists(OrchestratorDir(q.Name)) {
				return r, nil
			}
			return r, fmt.Errorf("not an admission-only registration")
		}
		if e := os.Remove(filepath.Join(OrchestratorConfigDir(), q.Name+".md")); e != nil && !os.IsNotExist(e) {
			return r, e
		}
		return r, os.RemoveAll(OrchestratorDir(q.Name))
	}
	if q.Action == "orchestrator-apply" {
		if q.ScopeOwner != nil {
			_, e := RegisterOrchestratorScope(q.Order, *q.ScopeOwner, false)
			r.ScopeRegistered = e == nil
			return r, e
		}
		s, e := ApplyOrchestrator(q.Order, false)
		if e != nil {
			return r, e
		}
		if q.Note != "" {
			if e = os.WriteFile(filepath.Join(OrchestratorDir(s.Name), "order.md"), []byte(q.Note), 0600); e != nil {
				return r, e
			}
		}
		return r, LaunchOrchestrator(s.Name)
	}
	if strings.HasPrefix(q.Name, "o-") && orchestratorRPCAction(q.Action) {
		name := strings.TrimPrefix(q.Name, "o-")
		spec, e := LoadOrchestrator(name)
		if e != nil {
			return r, e
		}
		if e = checkRunWorkspace(q.WorkspaceName, Meta{WorkspaceName: spec.WorkspaceName}); e != nil {
			return r, e
		}
		switch q.Action {
		case "say", "peer-send":
			id, e := sayOrchestratorReceipt(name, q.Note, q.Level, steerLabel(q.Caller), q.ExpectedReply)
			if e == nil {
				r.SteerID, r.Delivery = id, steer.TurnBoundary
				e = LaunchOrchestrator(name)
			}
			return r, e
		case "stop", "pause", "resume", "wake", "retire":
			if e := OrchestratorControl(name, q.Action, q.To); e != nil {
				return r, e
			}
			if q.Action == "wake" || q.Action == "retire" {
				return r, LaunchOrchestrator(name)
			}
			return r, nil
		case "adopt":
			res, e := AdoptOrchestrator(name, q.To)
			r.Adopt = &res
			return r, e
		case "logs":
			p := filepath.Join(OrchestratorDir(name), "supervisor.log")
			if q.Round > 0 {
				p = filepath.Join(OrchestratorDir(name), "rounds", fmt.Sprintf("%03d", q.Round), "trace")
			}
			b, e := os.ReadFile(p)
			r.Log = string(b)
			return r, e
		case "show":
			r.Notices, _ = PendingOrchestratorNotices(name)
			r.Files = map[string]string{}
			if entries, e := os.ReadDir(filepath.Join(OrchestratorDir(name), "rounds")); e == nil {
				for _, f := range entries {
					r.Names = append(r.Names, f.Name())
				}
			}
			for _, f := range append([]string{"order.md"}, OrchestratorShowFiles...) {
				b, e := os.ReadFile(filepath.Join(OrchestratorDir(name), f))
				if e != nil && !os.IsNotExist(e) {
					return r, e
				}
				r.Files[f] = string(b)
			}
			r.Files["steer.json"] = steerReceipts(OrchestratorDir(name))
			if rb, re := os.ReadFile(filepath.Join(OrchestratorDir(name), recoveryFile)); re == nil {
				r.Files[recoveryFile] = string(rb)
			}
			if c := steerCounts(OrchestratorDir(name)); c != nil {
				r.Message = c.Long()
			}
			r.Journal = timeline(orchestratorUpdates(name))
			return r, nil
		}
	}

	if e := os.MkdirAll(Root(), 0700); e != nil {
		return r, e
	}
	live, e := liveNames()
	if e != nil {
		return r, e
	}
	if e = addReservations(live); e != nil {
		return r, e
	}
	occupied, e := occupiedRuns()
	if e != nil {
		return r, e
	}
	r.Running = len(occupied)
	if q.Action == "sweep" {
		return r, SweepQueue()
	}
	if q.Action == "recover" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		var rep RecoveryReport
		if q.DryRun {
			rep, e = PreviewRecovery(ctx)
		} else {
			rep, e = SweepRecovery(ctx)
		}
		r.Recovery = &rep
		return r, e
	}
	if q.Action == "recover-status" {
		rep, err := RecoveryStatus(recoveryNow())
		r.Recovery = &rep
		return r, err
	}
	if q.Action == "recover-hold" {
		switch q.Hold {
		case "set":
			var dur time.Duration
			if strings.TrimSpace(q.HoldFor) != "" {
				dur, e = time.ParseDuration(q.HoldFor)
				if e != nil || dur <= 0 {
					return r, fmt.Errorf("hold duration must be positive")
				}
			}
			by := LocalSender()
			if q.Caller != nil && q.Caller.Session != "" {
				by = q.Caller.Session
			}
			h, err := SetRecoveryHold(dur, q.HoldReason, by)
			if err != nil {
				return r, err
			}
			rep, _ := RecoveryStatus(recoveryNow())
			rep.Hold = &h
			r.Recovery = &rep
			return r, nil
		case "release":
			if err := ReleaseRecoveryHold(); err != nil {
				return r, err
			}
			rep, err := RecoveryStatus(recoveryNow())
			r.Recovery = &rep
			return r, err
		default:
			return r, fmt.Errorf("unknown recovery hold action %q", q.Hold)
		}
	}
	if q.Action == "recover-control" {
		rec, err := ControlItemRecovery(q.Name, q.Disable, q.Reset, q.Note)
		r.RecoveryRecord = &rec
		return r, err
	}
	if q.Action == "workspace-gc" {
		count, err := gcWorkspaceSlots(time.Now())
		r.Message = fmt.Sprintf("removed %d idle checkout slots", count)
		return r, err
	}
	if q.Action == "prune" {
		return handlePrune(context.Background(), q)
	}
	if q.Action == "compact-all" {
		r.Message, e = compactDispatch("", true)
		return r, e
	}
	if q.Action == "list" {
		inv, err := sandbox.DefaultStore().List()
		if err != nil {
			return r, err
		}
		r.Sandboxes = &inv
		r.SandboxSummary = inv.Active
		r.SandboxesRunning = len(inv.Active)
		policy, err := targetPolicy()
		if err != nil {
			return r, fmt.Errorf("target admission config: %w", err)
		}
		r.Cap, r.Free = policy.Cap, max(0, policy.Cap-r.Running)
		if r.Orchestrators, e = LiveOrchestrators(); e != nil {
			return r, e
		}
		if HostChannel != nil {
			r.Channel = HostChannel()
		}
		if HostUpdateStatus != nil {
			r.UpdateHold, r.UpdateDeferred = HostUpdateStatus()
		}
		if e := handleList(q, &r, occupied); e != nil {
			return r, e
		}
		unlockQueue, err := lockRoot()
		if err != nil {
			return r, err
		}
		entries, err := queueEntries()
		unlockQueue()
		if err != nil {
			return r, err
		}
		for i, entry := range entries {
			if checkRunWorkspace(q.WorkspaceName, entry.Request.Meta) != nil {
				continue
			}
			r.Names = append(r.Names, entry.Request.Name)
			if row := listRow(Row{Kind: "run", Meta: entry.Request.Meta, State: "queued", Position: i + 1, Error: entry.Waiting}); q.Filter.keep(row) {
				r.Rows = append(r.Rows, row)
			}
		}
		if e := addOrchestratorRows(&r); e != nil {
			return r, e
		}
		if q.Filter != nil {
			rows := r.Rows[:0]
			for _, row := range r.Rows {
				if row.Kind != "orch" || q.Filter.keep(row) {
					rows = append(rows, row)
				}
			}
			r.Rows = rows
		}
		r.HostMirrored = HostMirrors(q.WorkspaceName)
		if q.WorkspaceName != "" {
			rows := r.Rows[:0]
			for _, row := range r.Rows {
				if checkRunWorkspace(q.WorkspaceName, row.Meta) == nil {
					rows = append(rows, row)
				}
			}
			r.Rows = rows
		}
		return r, nil
	}
	if !ValidName(q.Name) {
		return r, fmt.Errorf("invalid name")
	}
	dir := filepath.Join(Root(), q.Name)
	var m Meta
	if readJSON(filepath.Join(dir, "meta.json"), &m) == nil {
		if err := checkRunWorkspace(q.WorkspaceName, m); err != nil {
			return r, err
		}
		switch q.Action {
		case "rework", "retry", "amend", "say":
			w, err := workspace.Named(workspaceOfRun(m.WorkspaceName))
			if err != nil {
				return r, err
			}
			if err = w.RequireHost(hostlabel.Self(os.Hostname)); err != nil {
				return r, err
			}
			if m.WorkspaceName != "" {
				q.WorkspaceName = w.Name
			}
		}
	}
	if q.Action == "attach-route" {
		if err := readJSON(filepath.Join(dir, "meta.json"), &m); err != nil {
			return r, err
		}
		r.AttachHost = m.Forward
		if m.Forward == nil {
			logPath := filepath.Join(dir, "log")
			if home, err := os.UserHomeDir(); err == nil {
				if rel, err := filepath.Rel(home, logPath); err == nil && filepath.IsLocal(rel) {
					logPath = "~/" + filepath.ToSlash(rel)
				}
			}
			r.LogPath = logPath
		}
		return r, nil
	}
	if readJSON(filepath.Join(dir, "meta.json"), &m) == nil && m.Forward != nil {
		if q.APILocalOnly {
			return r, fmt.Errorf("order not found")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		return routeRPC(ctx, *m.Forward, q)
	}
	if q.Action == "mirror-snapshot" {
		r.MirroredOrder, r.Tag = readOrderMirror(q.Name, workspaceOfRun(q.WorkspaceName))
		if r.MirroredOrder == nil || !dispatchtag.ValidTag(r.Tag) {
			r.Tag = ""
		}
		if r.MirroredOrder != nil && m.Name == q.Name && !m.Imported && m.Forward == nil && checkRunWorkspace(workspaceOfRun(q.WorkspaceName), m) == nil {
			r.MirroredOrder.Updates = mirrorUpdates(Root(), m)
		}
		return r, nil
	}
	if q.MirrorSnapshot && mirrorMutation(q) {
		previousStart := m.Start
		defer func() {
			launched := (q.Action == "start" || q.Action == "rework") && m.Start.After(previousStart)
			if r.MirroredOrder == nil && q.Action != "say" && (handleErr == nil || launched) {
				r.MirroredOrder, _ = readOrderMirror(q.Name, workspaceOfRun(name))
			}
			r.HostMirrored = HostMirrors(workspaceOfRun(name))
		}()
	}
	if q.Action == "adopt" {
		res, e := AdoptRun(q.Name, q.To)
		r.Adopt = &res
		return r, e
	}
	if q.Action == "show" || q.Action == "stop" {
		if response, found, err := controlQueued(q); found || err != nil {
			return response, err
		}
	}
	originalAction := q.Action
	if q.Action == "retry" {
		q.Action = "rework"
		if strings.TrimSpace(q.Note) == "" {
			q.Note = "Retry the existing order."
		}
	}
	if q.Action == "amend" {
		return amend(q)
	}
	if q.Action == "amend-check" || q.Action == "amend-import" {
		return receiveAmend(q, live)
	}
	if q.Resolve != "" && q.Action != "say" && q.Action != "rework" {
		return r, fmt.Errorf("resolve requires an ended run; cannot resolve %s on a running order", q.Resolve)
	}
	if q.Action == "say" || q.Action == "peer-send" {
		if strings.TrimSpace(q.Note) == "" {
			return r, fmt.Errorf("message required")
		}
		if readJSON(filepath.Join(dir, "meta.json"), &m) != nil {
			return r, fmt.Errorf("order not found: %s", q.Name)
		}
		unlock, err := lockRoot()
		if err != nil {
			return r, err
		}
		// A message may have waited behind a host move's root lock.
		// Resolve the owner again before choosing the inbox to append to.
		if readJSON(filepath.Join(dir, "meta.json"), &m) == nil && m.Forward != nil {
			unlock()
			if q.APILocalOnly {
				return r, fmt.Errorf("order not found")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			return routeRPC(ctx, *m.Forward, q)
		}
		live, err = liveNames()
		if err == nil {
			err = addReservations(live)
		}
		if err != nil {
			unlock()
			return r, err
		}
		if q.Resolve != "" && live[q.Name] {
			unlock()
			return r, fmt.Errorf("resolve requires an ended run; %s is running", q.Name)
		}
		if live[q.Name] || q.Action == "peer-send" {
			defer unlock()
			f, err := os.OpenFile(filepath.Join(dir, "inbox.md"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				return r, err
			}
			_, err = f.WriteString("\n## " + time.Now().UTC().Format(time.RFC3339Nano) + "\n\n" + q.Note + "\n")
			syncErr := f.Sync()
			closeErr := f.Close()
			if err == nil {
				err = syncErr
			}
			if err != nil {
				return r, err
			}
			if originalAction == "say" && recordAsk(&m, "say", q.Note, q.Caller) != "" {
				if err = WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
					return r, err
				}
			}
			// The message is a turn-boundary steer receipt too (RFC 0013):
			// injected at the run's next prompt, counted in ls and show.
			// hev steer passes its level; plain say and peer-send are notes.
			level := q.Level
			if level != steer.Urgent {
				level = steer.Note
			}
			rm, rerr := steer.RunStore(Root(), q.Name).Enqueue(level, q.Note, steerLabel(q.Caller), steer.TurnBoundary, 0)
			r.Message = "sent " + q.Name
			if rerr == nil {
				r.SteerID, r.Delivery = rm.ID, steer.TurnBoundary
				r.Message += " (" + rm.ID + ")"
			} else {
				r.Message += "; its steer receipt was not recorded: " + rerr.Error()
			}
			if q.Action == "peer-send" {
				r.DeliveryStatus = "delivered to run inbox"
				r.Message = "delivered to run inbox"
				if !live[q.Name] {
					r.DeliveryStatus = "held for ended run"
					r.Message = "held in ended run inbox; no rework started"
				}
			}
			if live[q.Name] {
				if queued := queuedRound(dir); queued != "" {
					r.Message = queued
					r.DeliveryStatus = "queued for next round"
				}
			}
			return r, closeErr
		}
		unlock()
		q.Action = "rework"
		if e := admitOrchestrator(q); e != nil {
			return r, e
		}
	}
	if q.Action == "start" || q.Action == "rework" {
		// launchParent is the ask span that launched this attempt.
		launchParent := ""
		unlock, e := lockRoot()
		if e != nil {
			return r, e
		}
		locked := true
		defer func() {
			if locked {
				if q.Action == "start" && classRejectionReleases(handleErr) {
					releaseClassSlotLocked(slot)
					released = true
				}
				unlock()
			}
		}()
		if q.Action == "rework" {
			if err := checkCheckoutIdle(dir); err != nil {
				return r, err
			}
		}
		if q.Action == "rework" && readJSON(filepath.Join(dir, "meta.json"), &m) == nil && m.Forward != nil {
			unlock()
			locked = false
			if q.APILocalOnly {
				return r, fmt.Errorf("order not found")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			if originalAction == "retry" {
				q.Action = "retry"
			}
			return routeRPC(ctx, *m.Forward, q)
		}
		occupied, e := occupiedRuns()
		if e != nil {
			return r, e
		}
		if q.Action == "rework" && (occupied[q.Name] || processRecordMayBeLive(filepath.Join(dir, "supervisor.json")) || processRecordMayBeLive(filepath.Join(dir, "admission.json")) || activeRecoveryLeaseOccupies(dir)) {
			return r, fmt.Errorf("stop running order before rework")
		}
		policy, err := targetPolicy()
		if err != nil {
			return r, fmt.Errorf("target admission config: %w", err)
		}
		if q.APILocalOnly && len(policy.Admission.Repos) == 0 && len(policy.Admission.Owners) == 0 {
			return r, fmt.Errorf("API execution requires an explicit repository allowlist")
		}
		cap := policy.Cap
		// A sender's ceiling applies when it sends. A queued request carries
		// the ceiling from enqueue time; on dequeue the receiver's current
		// policy decides, so raising the cap frees a waiting FIFO.
		if q.Cap > 0 && q.Cap < cap && !q.Dequeue {
			cap = q.Cap
		}
		if q.excludeFinished != "" {
			delete(occupied, q.excludeFinished)
		}
		if q.Action == "start" && q.Meta.Parent == "" {
			entries, err := queueEntries()
			if err != nil {
				return r, err
			}
			if q.Dequeue {
				if len(entries) == 0 || entries[0].Request.Name != q.Name {
					return r, fmt.Errorf("queue head changed")
				}
				exclude := q.excludeFinished
				q = entries[0].Request
				q.excludeFinished = exclude
				q.Dequeue = true
			} else if len(occupied) >= cap || len(entries) > 0 {
				// A queued order holds no class slot. Its probe's reservation
				// is released here, and dequeue admits the class like any start.
				releaseClassSlotLocked(slot)
				released = true
				return enqueue(q)
			}
		}
		if e = CheckCap(len(occupied), cap); e != nil {
			return r, e
		}
		if e = reserveOrchestratorBudget(q, occupied); e != nil {
			return r, e
		}
		if q.Action == "start" {
			var o Order
			o, e = Parse(q.Order)
			if e != nil {
				return r, e
			}
			if (o.Name != q.Name && q.Meta.Parent != o.Name) || q.Meta.Name != q.Name {
				return r, fmt.Errorf("order name mismatch")
			}
			if e = admitClass(policy.Classes, o.Class, q.Name, occupied); e != nil {
				return r, e
			}
			m = q.Meta
			selected, err := workspace.Named(workspaceOfRun(m.WorkspaceName))
			if err != nil {
				return r, err
			}
			if err = selected.RequireHost(hostlabel.Self(os.Hostname)); err != nil {
				return r, err
			}
			m.Compacted, m.HeadSHA, m.WorkspaceBase, m.WorkspaceCap = false, "", "", 0
			if m.Sender == "" {
				m.Sender = LocalSender()
			}
			// An owner's start may carry who it is for (inherited from an
			// orchestrator or a parent run); a teammate's never does, since
			// HandleAs rebinds it to the teammate.
			if m.RequestedBy == "" {
				m.RequestedBy = m.Sender
			}
			// Launch settings are resolved on this host; never persist sender-supplied values.
			m.LaunchEnv, m.LaunchResolved = nil, false
			m.ChoiceProvenance = nil
			// So is the context bundle, including the base commit it pins.
			m.ContextBundle, m.ContextDigest, m.ContextRecipeSHA256 = nil, "", ""
			if m.Parent != "" {
				cfg, err := loadTarget(m.ConfigPath, m.Host)
				if err != nil {
					return r, fmt.Errorf("validator config: %w", err)
				}
				route, ok := cfg.Hosts[m.ParentHostName]
				if !ok {
					err := fmt.Errorf("validator has no parent route for host %q; add a matching hosts entry to the validator config", m.ParentHostName)
					if e = os.Mkdir(dir, 0700); e != nil {
						return r, e
					}
					if e = WriteJSON(filepath.Join(dir, "meta.json"), m); e != nil {
						return r, e
					}
					if e = WriteJSON(filepath.Join(dir, "result.json"), Result{AdmissionFailed: true, SameHost: m.SameHost, ExitCode: 1, End: time.Now().UTC(), Validation: "fail", Error: err.Error()}); e != nil {
						return r, e
					}
					return r, err
				}
				m.ParentHost = route
				m.ParentHost.Env = nil
			}
			if m.Parent == "" {
				m.Order = o
			}
			m.Tag = ResolveTag(o, m.Tag, q.Orchestrator)
			// Never a sender-supplied value: only a swarm's identity sets it.
			m.Swarm = swarmIdentity(q.Orchestrator)
			// Occupancy reads the class from metadata, never the sender's copy.
			m.Class = o.Class
			m.Host = q.Meta.Host
			if m.Parent == "" {
				m.Branch = "d/" + q.Name
			}
			m.Start = time.Now().UTC()
			m.Lineage = ""
			sanitizeTrace(&m)
			if e = os.Mkdir(dir, 0700); e != nil {
				if os.IsExist(e) {
					return r, fmt.Errorf("%w: %s", errRunExists, q.Name)
				}
				return r, fmt.Errorf("cannot create run directory: %w", e)
			}
			defer func() {
				if handleErr != nil {
					if errors.Is(handleErr, errLaunchUnconfirmed) {
						_ = WriteJSON(filepath.Join(dir, "meta.json"), m)
						recordUnconfirmed(dir, m, handleErr)
						return
					}
					// Keep even early setup failures visible and explicitly removable.
					_ = WriteJSON(filepath.Join(dir, "meta.json"), m)
					_ = WriteJSON(filepath.Join(dir, "result.json"), Result{AdmissionFailed: true, ExitCode: 1, Start: m.Start, End: time.Now().UTC(), Branch: m.Branch, Error: handleErr.Error()})
				}
			}()
			if e = os.WriteFile(filepath.Join(dir, "order.md"), []byte(q.Order), 0600); e != nil {
				return r, e
			}
			if e = WriteJSON(filepath.Join(dir, "meta.json"), m); e != nil {
				return r, e
			}
			if e = reserve(dir); e != nil {
				return r, e
			}
			defer os.Remove(filepath.Join(dir, "admission.json"))
			if e = awaitUpdateSwitch(); e != nil {
				return r, e
			}
			if q.Dequeue {
				if e = os.Remove(queuePath(q.Name)); e != nil {
					return r, e
				}
			}
			_ = os.Remove(classReservationPath(q.Name))
			unlock()
			locked = false
			cfg, err := loadTarget(m.ConfigPath, m.Host)
			if err != nil && (!os.IsNotExist(err) || m.ConfigPath != "") {
				return r, fmt.Errorf("target config: %w", err)
			}
			pro, err := workspacePro(policy.WorkspacePolicy)
			if err != nil {
				return r, err
			}
			if pro {
				m.WorkspaceCap = policy.Cap
			}
			resolveOrderChoice(&m, q.Order)
			resolveLaunch(&m, cfg)
			repoRoot := q.Workspace
			if repoRoot == "" {
				repoRoot = cfg.Workspace
			}
			if m.WorkspaceName != "" {
				selected, err := workspace.Named(m.WorkspaceName)
				if err != nil {
					return r, err
				}
				if m.WorkspaceName != workspace.Default {
					repoRoot = selected.Dir
				}
			}
			repo := resolveRepo(m.Repo, repoRoot)
			m.ResolvedRepo = repo
			if e = admitTargetRepo(repo, m.Repo, m.Host); e != nil {
				return r, e
			}
			if _, e = command("", "git", "-C", repo, "fetch", "--no-write-fetch-head", "origin"); e != nil {
				return r, e
			}
			gitArgs := []string{"-C", repo, "worktree", "add", "-b", m.Branch, filepath.Join(dir, "wt"), "origin/" + m.Base}
			if m.Parent != "" {
				remoteHead, err := command(repo, "git", "rev-parse", "origin/"+m.Branch)
				if err != nil || remoteHead != m.Revision {
					e = fmt.Errorf("recorded head is not the pushed branch head")
					return r, e
				}
				gitArgs = []string{"-C", repo, "worktree", "add", "--detach", filepath.Join(dir, "wt"), m.Revision}
				_ = os.MkdirAll(filepath.Join(dir, "evidence"), 0700)
			}
			if pro {
				base := "refs/remotes/origin/" + m.Base
				if m.Parent != "" {
					base = m.Revision
				}
				if m.WorkspaceBase, e = command(repo, "git", "rev-parse", "--verify", "--end-of-options", base+"^{commit}"); e != nil {
					return r, fmt.Errorf("cannot resolve checkout base")
				}
				gitArgs[len(gitArgs)-1] = m.WorkspaceBase
			}
			if e = addDispatchWorkspace(gitArgs, m.WorkspaceBase, pro && policy.WorkspacePolicy.Driver != "git"); e != nil {
				return r, e
			}
			m.WorktreeCreated = true
			m.BranchCreated = m.Parent == ""
		} else {
			if e = readJSON(filepath.Join(dir, "meta.json"), &m); e != nil {
				return r, e
			}
			if e = admitClass(policy.Classes, m.Class, q.Name, occupied); e != nil {
				return r, e
			}
			cfg, err := loadTarget(m.ConfigPath, m.Host)
			if err != nil && (!os.IsNotExist(err) || m.ConfigPath != "") {
				return r, err
			}
			pro, err := workspacePro(policy.WorkspacePolicy)
			if err != nil {
				return r, err
			}
			if m.Compacted {
				if e = admitTargetRepo(m.ResolvedRepo, m.Repo, m.Host); e != nil {
					return r, e
				}
				if e = restoreWorkspace(dir, &m); e != nil {
					return r, e
				}
			}
			if _, e = os.Stat(filepath.Join(dir, "wt")); e != nil {
				return r, fmt.Errorf("worktree was cleaned")
			}
			if e = admitTargetRepo(filepath.Join(dir, "wt"), m.Repo, m.Host); e != nil {
				return r, e
			}
			m.WorkspaceCap = 0
			if pro {
				m.WorkspaceCap = policy.Cap
			}

			if q.FromValidation {
				q.Note, e = validationNote(dir)
				if e != nil {
					return r, e
				}
			}
			if strings.TrimSpace(q.Note) == "" {
				return r, fmt.Errorf("rework note required")
			}
			var commitDecision func() error
			if q.Resolve != "" {
				by := q.Orchestrator
				if by == "" {
					by = q.Meta.Sender
				}
				d, commit, err := resolveDecision(dir, q.Resolve, q.Note, by)
				if err != nil {
					return r, err
				}
				q.Note, commitDecision = decisionNote(d), commit
			}
			launchParent = recordAsk(&m, originalAction, q.Note, q.Caller)
			priorHistory := history(dir, m)
			currentOrder, err := os.ReadFile(filepath.Join(dir, "order.md"))
			if err != nil {
				return r, err
			}
			before := string(currentOrder)
			revised := before + "\n## Rework\n\n" + q.Note + "\n"
			if e = atomicOrder(dir, revised); e != nil {
				return r, e
			}
			// The answer is recorded with the revised order, so a rework whose
			// launch fails can be retried with it instead of resolved again.
			if commitDecision != nil {
				if e = commitDecision(); e != nil {
					return r, e
				}
			}
			priorHistory.Revisions = append(priorHistory.Revisions, Revision{Number: len(priorHistory.Revisions) + 1, Time: time.Now().UTC(), Order: revised, Diff: orderDiff(before, revised)})
			if e = WriteJSON(filepath.Join(dir, "history.json"), priorHistory); e != nil {
				return r, e
			}

			for _, file := range []string{"result.json", "report.md", "status.md", "log", "inbox.md"} {
				p := filepath.Join(dir, file)
				if _, e = os.Stat(p); e == nil {
					if e = os.Rename(p, p+"."+fmt.Sprint(time.Now().UnixNano())); e != nil {
						return r, e
					}
				}
			}
			resolveLaunch(&m, cfg)
			if m.Every == "" {
				newAttempt(&m)
			}
			m.Recovered = 0
			resetRecoveryForOperatorRestart(dir, "run", q.Name, true)
			if e = reserve(dir); e != nil {
				return r, e
			}
			defer os.Remove(filepath.Join(dir, "admission.json"))
			if e = awaitUpdateSwitch(); e != nil {
				return r, e
			}
			if !q.FromValidation {
				if e = resetValidation(dir); e != nil {
					return r, e
				}
			}
			unlock()
			locked = false
			resolveOrderChoice(&m, revised)
		}
		// Serialize cancellation with the final launch handoff.
		unlockLaunch, err := lockRoot()
		if err != nil {
			return r, err
		}
		defer unlockLaunch()
		if q.Action == "start" && exists(filepath.Join(dir, "stop")) {
			r.Message = "cancelled " + q.Name
			return r, nil
		}
		_ = os.Remove(filepath.Join(dir, "stop"))
		_ = os.Remove(filepath.Join(dir, "supervisor.json"))
		beginAttempt(&m, launchParent)
		// The worktree exists and nothing has launched: build this attempt's
		// context bundle, record the attempt either way, and launch only if
		// the bundle was built.
		orderText, e := os.ReadFile(filepath.Join(dir, "order.md"))
		if e != nil {
			return r, e
		}
		contextErr := prepareContext(dir, &m, string(orderText))
		if e = WriteJSON(filepath.Join(dir, "meta.json"), m); e != nil {
			return r, e
		}
		h := history(dir, m)
		if q.Action == "rework" {
			h.Attempts = append(h.Attempts, Attempt{Number: len(h.Attempts) + 1, Revision: len(h.Revisions), Meta: m})
		}
		if e = WriteJSON(filepath.Join(dir, "history.json"), h); e != nil {
			return r, e
		}
		if contextErr != nil {
			if q.Action == "rework" {
				failAttempt(dir, m, contextErr)
			}
			return r, contextErr
		}
		if m.Sandbox {
			_ = os.Remove(filepath.Join(dir, "sandbox.json"))
		}
		if e = runLauncher(dir, q.Name); e != nil {
			if q.Action == "rework" && errors.Is(e, errLaunchUnconfirmed) {
				recordUnconfirmed(dir, m, e)
			}
			return r, e
		}
		r.Tag = m.Tag
		r.Message = launchConfirmation(q.Name, m)
		if m.Sandbox {
			receipt, err := awaitSandboxReceipt(dir)
			if err != nil {
				return r, err
			}
			r.Message += fmt.Sprintf(" [%s · %dms]", receipt.ID, receipt.RestoreMS)
		}
		r.Harness, r.Model, r.ChoiceProvenance = m.Harness, m.Model, m.ChoiceProvenance
		return r, nil
	}
	if e = readJSON(filepath.Join(dir, "meta.json"), &m); e != nil {
		return r, fmt.Errorf("order not found: %s", q.Name)
	}
	switch q.Action {
	case "validation-reserve":
		unlock, err := lockRoot()
		if err != nil {
			return r, err
		}
		defer unlock()
		if q.Meta.Revision != "" && q.Meta.Revision != currentHead(dir) {
			return r, fmt.Errorf("implementation head changed before validation reservation")
		}
		r.Message, e = reserveValidation(dir, q.Name)
		if e == nil && q.Caller != nil {
			// An explicit validate is a follow-up ask on the source run.
			var current Meta
			if readJSON(filepath.Join(dir, "meta.json"), &current) == nil {
				if r.AskSpan = recordAsk(&current, "validate", q.Note, q.Caller); r.AskSpan != "" {
					e = WriteJSON(filepath.Join(dir, "meta.json"), current)
				}
			}
		}
	case "validation-result":
		unlock, err := lockRoot()
		if err != nil {
			return r, err
		}
		e = recordValidation(dir, q.ValidationRecord)
		unlock()
		if e == nil && q.ValidationRecord.Verdict != nil {
			for _, record := range validationRecords(dir) {
				if record.Name == q.ValidationRecord.Name && record.State != "stale" {
					validationNotificationLauncher(dir, m)
					break
				}
			}
		}
	case "show":
		r.Tag = m.Tag
		h := history(dir, m)
		r.History = &h
		r.Active = occupied[q.Name]
		var pending Result
		if readJSON(filepath.Join(dir, "result.json"), &pending) == nil {
			reconcileLaunch(dir, &pending)
		}
		r.Files = map[string]string{}
		r.ReviewNotes = reviewNotesStatus(dir)
		for _, f := range []string{"meta.json", "order.md", "status.md", "report.md", "result.json", "inbox.md", "validation.json", "verdict.json", "schedule.json", "round-notes.md", "decisions.json", reviewnotes.FileName, attention.StatusFile, recoveryFile} {
			b, _ := os.ReadFile(filepath.Join(dir, f))
			if f == "status.md" && len(b) > 12000 {
				b = b[len(b)-12000:]
			}
			if f == "meta.json" {
				var public Meta
				if json.Unmarshal(b, &public) == nil {
					b, _ = json.MarshalIndent(public, "", "  ")
				}
			}
			r.Files[f] = string(b)
		}
		r.Files["steer.json"] = steerReceipts(dir)
		r.Journal = timeline(mirrorUpdates(Root(), m))
		var result Result
		_ = readJSON(filepath.Join(dir, "result.json"), &result)
		if result.Session != "" {
			r.Message = "hev traces show " + result.Session
		}
		if c := steerCounts(dir); c != nil {
			if r.Message != "" {
				r.Message += "\n"
			}
			r.Message += c.Long()
		}
	case "review-fetch":
		r.Review, e = reviewFetch(dir, m, q)
	case "compact":
		r.Message, e = compactDispatch(q.Name, false)
	case "close":
		var closed Response
		closed, e = closeRun(dir, q)
		r.Message, r.Files = closed.Message, closed.Files
	case "logs":
		if q.APILogLimit != 0 {
			r.Log, r.Offset, r.Active, e = readAPILog(dir, q, live[q.Name])
			return r, e
		}
		f, err := os.Open(filepath.Join(dir, "log"))
		if err != nil && !os.IsNotExist(err) {
			return r, err
		}
		if err == nil {
			defer f.Close()
			info, err := f.Stat()
			if err != nil {
				return r, err
			}
			offset := q.Offset
			if offset < 0 || offset > info.Size() {
				offset = 0
			}
			if _, err = f.Seek(offset, io.SeekStart); err != nil {
				return r, err
			}
			b, err := io.ReadAll(f)
			if err != nil {
				return r, err
			}
			r.Log, r.Offset = string(b), offset+int64(len(b))
			r.Active = live[q.Name] || r.Offset < info.Size()
		} else {
			r.Active = live[q.Name]
		}
	case "stop":
		unlockStop, err := lockRoot()
		if err != nil {
			return r, err
		}
		defer unlockStop()
		if q.APILocalOnly {
			if readJSON(filepath.Join(dir, "meta.json"), &m) != nil || m.Forward != nil || checkRunWorkspace(q.WorkspaceName, m) != nil {
				return r, fmt.Errorf("order not found")
			}
			var ended Result
			if readJSON(filepath.Join(dir, "result.json"), &ended) == nil && !ended.End.IsZero() {
				return r, fmt.Errorf("order already ended")
			}
		}
		e = os.WriteFile(filepath.Join(dir, "stop"), nil, 0600)
		clearRecoveryEvidenceForTerminalAction(dir, "explicit stop file present")
		if !supervisorLive(dir) && !processRecordMayBeLive(filepath.Join(dir, "supervisor.json")) && !workerSupervisorMayOccupy(dir) {
			clearRunLaunch(dir)
			e = stopHarness(dir)
			if e == nil {
				var result Result
				_ = readJSON(filepath.Join(dir, "result.json"), &result)
				if result.End.IsZero() {
					result.ExitCode, result.Stopped, result.Signal = 143, true, "killed"
					result.End, result.Branch = time.Now().UTC(), m.Branch
					if result.Start.IsZero() {
						result.Start = m.Start
					}
					result.Head, _ = command(filepath.Join(dir, "wt"), "git", "rev-parse", "HEAD")
					e = WriteJSON(filepath.Join(dir, "result.json"), result)
				}
			}
		}
		r.Message = "stopping " + q.Name
	case "clean":
		unlock, err := lockRoot()
		if err != nil {
			return r, err
		}
		defer unlock()
		if err := checkCheckoutIdle(dir); err != nil {
			return r, err
		}

		live, err = liveNames()
		if err == nil {
			err = addReservations(live)
		}
		if err != nil {
			return r, err
		}
		if err := readJSON(filepath.Join(dir, "meta.json"), &m); err != nil {
			return r, fmt.Errorf("order not found: %s", q.Name)
		}
		if m.Forward != nil {
			return r, fmt.Errorf("run moved to another host")
		}
		if q.APILocalOnly && checkRunWorkspace(q.WorkspaceName, m) != nil {
			return r, fmt.Errorf("order not found")
		}
		occupiedClean, err := occupiedRuns()
		if err != nil {
			return r, err
		}
		if live[q.Name] || occupiedClean[q.Name] || processRecordMayBeLive(filepath.Join(dir, "supervisor.json")) || processRecordMayBeLive(filepath.Join(dir, "admission.json")) || activeRecoveryLeaseOccupies(dir) {
			return r, fmt.Errorf("stop running order before clean")
		}
		var result Result
		if readJSON(filepath.Join(dir, "result.json"), &result) == nil {
			reconcileLaunch(dir, &result)
		}
		if result.LaunchUnconfirmed {
			return r, fmt.Errorf("launch unconfirmed; inspect ls/show after launch grace period before clean")
		}
		clearRunLaunch(dir)
		failedAdmission := readJSON(filepath.Join(dir, "result.json"), &result) == nil && result.AdmissionFailed
		if _, err := os.Stat(filepath.Join(dir, "wt")); err == nil && (!failedAdmission || m.WorktreeCreated) {
			_, e = command("", "git", "-C", filepath.Join(dir, "wt"), "worktree", "remove", filepath.Join(dir, "wt"))
		}
		if e == nil && failedAdmission && !q.APILocalOnly {
			// A failed supervisor launch may already have created the branch.
			// Only remove a merged implementation branch, never the
			// existing source branch used by a detached validator worktree.
			if m.BranchCreated && m.Parent == "" && m.Branch != "" {
				if _, err := command("", "git", "-C", m.ResolvedRepo, "show-ref", "--verify", "refs/heads/"+m.Branch); err == nil {
					_, e = command("", "git", "-C", m.ResolvedRepo, "branch", "-d", "--", m.Branch)
				}
			}
		}
		if e == nil && (failedAdmission || q.APILocalOnly) {
			e = os.RemoveAll(dir)
		}
		r.Message = "cleaned " + q.Name
	default:
		return r, fmt.Errorf("unknown action")
	}
	return r, e
}
func SortedHosts(m map[string]Response) []string {
	a := []string{}
	for k := range m {
		a = append(a, k)
	}
	sort.Strings(a)
	return a
}

// RemoteCommand applies the configured Unix executable search path.
func RemoteCommand(h Host, command string) string {
	remote := command
	if h.OS != "windows" && len(h.PathPrefix) > 0 {
		parts := []string{}
		for _, p := range h.PathPrefix {
			if strings.HasPrefix(p, "~/") {
				parts = append(parts, "\"$HOME\"/"+Quote(p[2:]))
			} else {
				parts = append(parts, Quote(p))
			}
		}
		remote = "PATH=" + strings.Join(parts, ":") + ":\"$PATH\" " + remote
	}
	return remote
}

func resolveRepo(repo, workspace string) string {
	repo = Expand(repo)
	// Recognize Windows drive and UNC paths even when inspecting from Unix.
	if absoluteRepo(repo) {
		return repo
	}
	if workspace == "" {
		workspace = "~/workspace"
	}
	return filepath.Join(Expand(workspace), repo)
}

func absoluteRepo(repo string) bool {
	return strings.HasPrefix(repo, "/") || filepath.IsAbs(Expand(repo)) || trace.WindowsPath(repo)
}
