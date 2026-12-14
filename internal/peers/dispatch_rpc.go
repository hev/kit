package peers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/internal/nodes"
	"github.com/hev/kit/internal/workspace"
)

// DispatchRPCPath serves the read-only dispatch actions in
// dispatch.HEVDActions to holders of the peers token.
const DispatchRPCPath = dispatch.HEVDRPCPath

// dispatchRPCTimeout bounds the hev dispatch rpc child below the listener's
// write timeout, so a wedged run directory answers with an error.
var dispatchRPCTimeout = 10 * time.Second

// dispatchRPCRunner runs one sanitized request. It is the same fixed
// `hev [--workspace=NAME] dispatch rpc` an unrestricted SSH caller reaches,
// never a shell. Tests replace it.
var dispatchRPCRunner = runDispatchRPC

func serveDispatchRPC(w http.ResponseWriter, r *http.Request) {
	owner, grant := r.Header.Get(dispatch.HEVDOwnerHeader) != "", r.Header.Get(dispatch.HEVDGrantHeader) != ""
	switch {
	case owner && grant:
		httpJSONError(w, http.StatusBadRequest, "present one credential, not both an owner key and a grant")
		return
	case owner:
		serveDispatchOwner(w, r)
		return
	case grant:
		serveDispatchGrant(w, r)
		return
	}
	var q dispatch.Request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, hevdnet.MaxWire))
	if err := dec.Decode(&q); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		http.Error(w, "invalid dispatch request", http.StatusBadRequest)
		return
	}
	safe, err := dispatch.HEVDRequest(q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), dispatchRPCTimeout)
	defer cancel()
	resp := dispatchRPCRunner(ctx, safe)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// Grant requests. dispatchMutationTimeout bounds one mutation's child (the
// same bound an SSH mutation gets); dispatchMutationWait is how long the
// HTTP reply waits for it before answering 202 (outcome not known yet),
// below the listener's 15 s write timeout.
var (
	dispatchMutationTimeout = 10 * time.Minute
	dispatchMutationWait    = 10 * time.Second
)

// grantAuthenticator resolves a grant's hevd credential. Tests replace it.
var grantAuthenticator = func(token string) (nodes.Access, error) { return nodes.Default().GrantHEVD(token) }

// dispatchGrantRunner runs one grant request through the forced-command
// path as grant id. Tests replace it.
var dispatchGrantRunner = runDispatchGrant

// serveDispatchGrant serves dispatch.HEVDGrantAction requests as the grant
// whose credential the request presents. The body is decoded strictly: any
// field outside dispatch.HEVDGrantBody is refused, as is a sender or
// requested_by other than the grant's own name.
func serveDispatchGrant(w http.ResponseWriter, r *http.Request) {
	grant, err := grantAuthenticator(r.Header.Get(dispatch.HEVDGrantHeader))
	if err != nil {
		httpJSONError(w, http.StatusUnauthorized, "grant credential unknown or revoked")
		return
	}
	var b dispatch.HEVDGrantBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, hevdnet.MaxWire))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		httpJSONError(w, http.StatusBadRequest, "invalid dispatch request (unknown or malformed field)")
		return
	}
	q, err := dispatch.HEVDGrantRequest(b, grant.Name)
	if err != nil {
		httpJSONError(w, http.StatusForbidden, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if !dispatch.HEVDMutation(q.Action) {
		ctx, cancel := context.WithTimeout(r.Context(), dispatchRPCTimeout)
		defer cancel()
		_ = json.NewEncoder(w).Encode(dispatchGrantRunner(ctx, grant.ID, q))
		return
	}
	key := r.Header.Get(dispatch.HEVDIdempotencyHeader)
	if !hevdnet.ValidIdempotencyKey(key) {
		httpJSONError(w, http.StatusBadRequest, "a dispatch mutation needs a valid Idempotency-Key")
		return
	}
	rec := idemRecord{Fingerprint: fingerprint(grant.ID, b), Grant: grant.Name, Action: q.Action, Name: q.Name}
	run, limit := dispatchGrantRunner, dispatchMutationTimeout
	writeMutation(w, key, rec, func() dispatch.Response {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		return run(ctx, grant.ID, q)
	})
}

// ownerAuthenticator resolves an owner key against the target's hashed
// owner keys, read fresh on every request. Tests replace it.
var ownerAuthenticator = func(token string) (hevdnet.OwnerKey, error) { return hevdnet.AuthenticateOwner("", token) }

// dispatchOwnerRunner runs one owner request through the unrestricted
// `hev [--workspace=NAME] dispatch rpc`, the command the owner's SSH key
// runs. Tests replace it.
var dispatchOwnerRunner = runDispatchRPC

// serveDispatchOwner serves dispatch.HEVDOwnerAction requests to a caller
// presenting an owner key. The body is the full dispatch.Request the owner
// would send over SSH, decoded with unknown fields refused; the listener
// token or a grant credential alone never reaches here.
func serveDispatchOwner(w http.ResponseWriter, r *http.Request) {
	key, err := ownerAuthenticator(r.Header.Get(dispatch.HEVDOwnerHeader))
	if err != nil {
		httpJSONError(w, http.StatusUnauthorized, "owner key unknown or revoked")
		return
	}
	var q dispatch.Request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, hevdnet.MaxWire))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&q); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		httpJSONError(w, http.StatusBadRequest, "invalid dispatch request (unknown or malformed field)")
		return
	}
	if err := dispatch.CheckHEVDOwnerRequest(q); err != nil {
		httpJSONError(w, http.StatusForbidden, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	run := dispatchOwnerRunner
	if !dispatch.HEVDOwnerMutation(q.Action) {
		ctx, cancel := context.WithTimeout(r.Context(), dispatchRPCTimeout)
		defer cancel()
		_ = json.NewEncoder(w).Encode(run(ctx, q))
		return
	}
	ik := r.Header.Get(dispatch.HEVDIdempotencyHeader)
	if !hevdnet.ValidIdempotencyKey(ik) {
		httpJSONError(w, http.StatusBadRequest, "a dispatch mutation needs a valid Idempotency-Key")
		return
	}
	rec := idemRecord{Fingerprint: fingerprint("owner:"+key.SHA256, q), Grant: "owner:" + key.Label, Action: q.Action, Name: q.Name}
	limit := dispatchMutationTimeout
	writeMutation(w, ik, rec, func() dispatch.Response {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		return run(ctx, q)
	})
}

// writeMutation runs mutate at most once for key and writes the reply:
// the result, a recorded replay, 409 for a reused key, 503 when full or
// busy, or 202 when the outcome is not known yet.
func writeMutation(w http.ResponseWriter, key string, rec idemRecord, mutate func() dispatch.Response) {
	out, err := idempotency().do(key, rec, dispatchMutationWait, mutate)
	switch {
	case errors.Is(err, errIdemConflict):
		httpJSONError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errIdemFull), errors.Is(err, errIdemBusy):
		httpJSONError(w, http.StatusServiceUnavailable, err.Error())
	case err != nil:
		httpJSONError(w, http.StatusInternalServerError, err.Error())
	case !out.Done:
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(dispatch.Response{Error: "outcome unknown: the mutation is running or was interrupted; inspect before retrying"})
	default:
		if out.Replay {
			w.Header().Set("Idempotent-Replay", "true")
		}
		_ = json.NewEncoder(w).Encode(out.Response)
	}
}

func httpJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{msg})
}

// hevExecutable is the hev binary hevd runs; tests replace it.
var hevExecutable = os.Executable

// runDispatchGrant runs `hev dispatch rpc --node ID`, exactly the forced
// command an SSH grant key runs, with the SSH_ORIGINAL_COMMAND that command
// accepts. The child authenticates the grant record again by ID, so a grant
// revoked meanwhile is refused there too.
func runDispatchGrant(ctx context.Context, id string, q dispatch.Request) dispatch.Response {
	if !nodes.ValidName(id) {
		return dispatch.Response{Error: "invalid grant"}
	}
	return runDispatchChild(ctx, []string{"dispatch", "rpc", "--node", id}, []string{"SSH_ORIGINAL_COMMAND=hev dispatch rpc"}, q)
}

func runDispatchRPC(ctx context.Context, q dispatch.Request) dispatch.Response {
	args := []string{"dispatch", "rpc"}
	// The workspace the request names, as the SSH path selects it
	// (dispatch.rpcTransport), always passed explicitly.
	name := q.WorkspaceName
	if name == "" {
		name = q.Meta.WorkspaceName
	}
	if name != "" {
		if !workspace.ValidName(name) {
			return dispatch.Response{Error: "invalid workspace name"}
		}
		args = append([]string{"--workspace=" + name}, args...)
	}
	return runDispatchChild(ctx, args, nil, q)
}

// runDispatchChild runs a fixed hev argv (never a shell) with q on stdin and
// bounded output.
func runDispatchChild(ctx context.Context, args, extraEnv []string, q dispatch.Request) dispatch.Response {
	exe, err := hevExecutable()
	if err != nil {
		return dispatch.Response{Error: "hevd cannot locate hev"}
	}
	body, err := json.Marshal(q)
	if err != nil {
		return dispatch.Response{Error: "invalid dispatch request"}
	}
	c := exec.CommandContext(ctx, exe, args...)
	c.WaitDelay = 2 * time.Second
	c.Stdin = bytes.NewReader(body)
	c.Env = append(dispatchRPCEnv(os.Environ()), extraEnv...)
	var out bytes.Buffer
	c.Stdout = &limitWriter{w: &out, n: hevdnet.MaxResponse}
	c.Stderr = io.Discard
	if err := c.Run(); err != nil && out.Len() == 0 {
		if ctx.Err() != nil {
			return dispatch.Response{Error: "dispatch rpc timed out on target"}
		}
		return dispatch.Response{Error: "dispatch rpc failed on target"}
	}
	var resp dispatch.Response
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		return dispatch.Response{Error: "invalid dispatch rpc response on target"}
	}
	return resp
}

// dispatchRPCEnv drops caller identity a daemon environment could carry:
// the request alone says which orchestrator, if any, is asking.
func dispatchRPCEnv(env []string) []string {
	out := env[:0:0]
	for _, v := range env {
		k, _, _ := strings.Cut(v, "=")
		switch strings.ToUpper(k) {
		case "HEV_DISPATCH_TAG", "HEV_RUN", "HEV_ORCHESTRATOR", "TMUX", "TMUX_PANE", "PEERS_FROM", "SSH_ORIGINAL_COMMAND", "HEV_REQUESTED_BY":
			continue
		}
		out = append(out, v)
	}
	return out
}

type limitWriter struct {
	w io.Writer
	n int64
}

func (l *limitWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.n {
		return 0, io.ErrShortWrite
	}
	l.n -= int64(len(p))
	return l.w.Write(p)
}
