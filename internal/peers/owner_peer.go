package peers

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/hev/kit/internal/dispatchtag"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/internal/peers/compat"
)

func ownerPeerPath(path string) bool {
	switch path {
	case hevdnet.PeerReadPath, hevdnet.PeerStatePath, hevdnet.PeerInboxPath, hevdnet.PeerChatPath:
		return true
	}
	return false
}

var (
	localPeerTarget = regexp.MustCompile(`^[A-Za-z0-9_%][A-Za-z0-9_.:% -]{0,254}$`)
	peerChatID      = regexp.MustCompile(`^[0-9a-f]{6}$`)
)

func serveOwnerPeer(w http.ResponseWriter, r *http.Request) {
	if _, err := ownerAuthenticator(r.Header.Get(hevdnet.OwnerHeader)); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWire))
	dec.DisallowUnknownFields()
	decode := func(q any) bool {
		return dec.Decode(q) == nil && dec.Decode(&struct{}{}) == io.EOF
	}
	var args []string
	var target, label string
	var input []byte
	switch r.URL.Path {
	case hevdnet.PeerReadPath:
		var q hevdnet.PeerReadRequest
		if decode(&q) && localPeerTarget.MatchString(q.Target) && q.Lines >= 0 {
			target = q.Target
			if q.Lines == 0 {
				q.Lines = 60
			}
			args = []string{"read", target, "-n", strconv.Itoa(min(q.Lines, hevdnet.MaxPeerLines))}
		}
	case hevdnet.PeerStatePath:
		var q hevdnet.PeerTarget
		if decode(&q) && localPeerTarget.MatchString(q.Target) {
			args = []string{"_state", q.Target}
		}
	case hevdnet.PeerInboxPath:
		var q hevdnet.PeerInboxRequest
		if decode(&q) && localPeerTarget.MatchString(q.Target) && q.Limit >= 0 && q.Limit <= 64 {
			target = q.Target
			args = []string{"inbox", "--session", target, "--peek"}
			for _, flag := range []struct {
				on   bool
				name string
			}{
				{q.All, "--all"}, {q.CurrentAll, "--current-all"}, {q.Pending, "--pending"}, {q.Count, "--count"}, {q.JSON, "--json"},
			} {
				if flag.on {
					args = append(args, flag.name)
				}
			}
			if q.Limit == 0 {
				q.Limit = 64
			}
			args = append(args, "--limit", strconv.Itoa(q.Limit))
		}
	case hevdnet.PeerChatPath:
		var q hevdnet.PeerChatRequest
		if decode(&q) && hevdnet.ValidHostName(q.Label) {
			label = q.Label
			switch {
			case q.Delivery == nil && peerChatID.MatchString(q.History):
				args = []string{"_chatlog", q.History}
			case q.History == "" && validPeerChat(q.Label, q.Delivery):
				args = []string{"_chat"}
				tag := r.Header.Get(dispatchtag.Header)
				if !dispatchtag.ValidTag(tag) {
					tag = ""
				}
				input, _ = json.Marshal(struct {
					*hevdnet.PeerChatDelivery
					Tag string `json:"dispatch_tag,omitempty"`
				}{q.Delivery, tag})
			}
		}
	}
	if args == nil {
		http.Error(w, "invalid peers request", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), inventoryTimeout)
	defer cancel()
	out, err := runOwnerPeer(ctx, args, label, input)
	if err != nil {
		http.Error(w, "peers operation failed on target", http.StatusBadGateway)
		return
	}

	wire := out
	if r.URL.Path != hevdnet.PeerStatePath {
		wire, err = json.Marshal(hevdnet.PeerText{Target: target, Text: string(out)})
	}
	if err != nil || len(wire) > maxWire || !json.Valid(wire) {
		http.Error(w, "invalid or oversized peers response", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(wire)
}

func validPeerChat(label string, d *hevdnet.PeerChatDelivery) bool {
	if d == nil || !peerChatID.MatchString(d.Thread.ID) || !validPeerChatSender(d.From) ||
		strings.TrimSpace(d.Message) == "" || len(d.To) == 0 || len(d.To) > 64 || len(d.Thread.Members) > 128 {
		return false
	}
	seen := make(map[string]bool, len(d.To))
	for _, target := range d.To {
		member := d.Thread.Members[label+"/"+target]
		if !localPeerTarget.MatchString(target) || seen[target] || member.Incarnation == "" || member.Joined <= member.Left {
			return false
		}
		seen[target] = true
	}
	return true
}

func validPeerChatSender(address string) bool {
	host, target, ok := strings.Cut(address, "/")
	return ok && hevdnet.ValidHostName(host) && localPeerTarget.MatchString(target)
}

func runOwnerPeer(ctx context.Context, args []string, label string, input []byte) ([]byte, error) {
	exe, err := hevExecutable()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, exe, append([]string{compat.NativeCommand}, args...)...)
	cmd.WaitDelay = time.Second
	cmd.Env = []string{}
	for _, v := range dispatchRPCEnv(os.Environ()) {
		key := strings.ToUpper(envKey(v))
		if strings.HasPrefix(key, "PEERS_REMOTE_") {
			continue
		}
		switch key {
		case compat.OwnerRPCEnv, "HEV_PEERS_ENGINE", "PEERS_HOST_LABEL", "PEERS_INBOX_TOKEN", "PEERS_STDIN_B64":
			continue
		}
		cmd.Env = append(cmd.Env, v)
	}
	cmd.Env = append(cmd.Env, compat.OwnerRPCEnv+"=1")
	if label != "" {
		cmd.Env = append(cmd.Env, "PEERS_HOST_LABEL="+label)
	}
	var out bytes.Buffer
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stdout = &limitWriter{w: &out, n: maxWire}
	cmd.Stderr = io.Discard
	err = cmd.Run()
	return out.Bytes(), err
}
