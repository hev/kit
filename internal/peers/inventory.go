package peers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/internal/peers/peerexec"
)

// InventoryPath serves this host's `peers ls --json` to holders of the peers
// token: names, states, branches and inbox summaries of local agents. It is
// read-only and runs one fixed argv; it never reads a pane's screen, takes
// terminal input or runs a command the request names.
const InventoryPath = "/v1/peers/inventory"

// inventoryTimeout bounds the child well below the client's 15 s total, so
// a wedged tmux on this host answers with an error rather than a hang.
var inventoryTimeout = 8 * time.Second

// inventoryRunner produces the ls document. Tests replace it.
var inventoryRunner = runInventory

type inventoryRequest struct {
	// Label is the caller's name for this host; it prefixes addresses, as
	// PEERS_HOST_LABEL does over SSH.
	Label string `json:"label"`
	All   bool   `json:"all,omitempty"`
}

func serveInventory(w http.ResponseWriter, r *http.Request) {
	var q inventoryRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&q); err != nil || dec.Decode(&struct{}{}) != io.EOF || !hevdnet.ValidHostName(q.Label) {
		httpJSONError(w, http.StatusBadRequest, "invalid inventory request")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), inventoryTimeout)
	defer cancel()
	start := time.Now()
	doc, err := inventoryRunner(ctx, q.Label, q.All)
	if err != nil {
		httpJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Hev-Elapsed-Ms", jsonInt(time.Since(start).Milliseconds()))
	_, _ = w.Write(doc)
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

type inventoryError string

func (e inventoryError) Error() string { return string(e) }

func runInventory(ctx context.Context, label string, all bool) ([]byte, error) {
	exe, err := hevExecutable()
	if err != nil {
		return nil, inventoryError("hevd cannot locate hev")
	}
	args := []string{"peers", "ls", "--json"}
	if all {
		args = append(args, "-a")
	}
	c := peerexec.Command(ctx, true, exe, args...)
	env := []string{}
	for _, v := range dispatchRPCEnv(os.Environ()) {
		if k := envKey(v); k == "HEV_PEERS_BACKEND" || k == "PEERS_HOSTS" || k == "HEV_PEERS_ENGINE" {
			continue
		}
		env = append(env, v)
	}
	c.Env = append(env, "PEERS_HOST_LABEL="+label)
	var out bytes.Buffer
	c.Stdout = &limitWriter{w: &out, n: hevdnet.MaxWire}
	c.Stderr = io.Discard
	err = peerexec.Run(c)
	if ctx.Err() != nil {
		return nil, inventoryError("peers inventory timed out on target")
	}
	if err != nil {
		return nil, inventoryError("peers inventory failed on target")
	}
	var doc struct {
		At    *float64        `json:"at"`
		Panes json.RawMessage `json:"panes"`
	}
	if json.Unmarshal(out.Bytes(), &doc) != nil || doc.At == nil || doc.Panes == nil {
		return nil, inventoryError("invalid peers inventory on target")
	}
	return out.Bytes(), nil
}

func envKey(v string) string {
	for i := 0; i < len(v); i++ {
		if v[i] == '=' {
			return v[:i]
		}
	}
	return v
}
