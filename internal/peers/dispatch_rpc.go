package peers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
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

func runDispatchRPC(ctx context.Context, q dispatch.Request) dispatch.Response {
	exe, err := os.Executable()
	if err != nil {
		return dispatch.Response{Error: "hevd cannot locate hev"}
	}
	args := []string{"dispatch", "rpc"}
	if q.WorkspaceName != "" {
		args = append([]string{"--workspace=" + q.WorkspaceName}, args...)
	}
	body, err := json.Marshal(q)
	if err != nil {
		return dispatch.Response{Error: "invalid dispatch request"}
	}
	c := exec.CommandContext(ctx, exe, args...)
	c.WaitDelay = 2 * time.Second
	c.Stdin = bytes.NewReader(body)
	c.Env = dispatchRPCEnv(os.Environ())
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
		switch k {
		case "HEV_ORCHESTRATOR", "TMUX", "TMUX_PANE", "PEERS_FROM":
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
