# Remote transport policy

How `hev` reaches another host, and what happens when that host is wedged.
The code is `internal/hevdnet` (policy and bounded client),
`internal/dispatch/transport.go` (dispatch routing) and
`internal/peers/hevd.go` (the hevd listener).

## Rule

1. **hevd first.** A host whose SSH alias has an endpoint in
   `[peers.hosts.ALIAS]` (`url`, `token`) is reached through its hevd for every
   operation hevd serves.
2. **No fallback.** When that endpoint is configured, a refused connection, a
   timeout, an HTTP error or an unreadable reply is returned as an error. The
   command never retries over SSH. An unreadable `[peers]` table is also an
   error, because it cannot say whether the host has an endpoint.
3. **Bounded.** Every hevd request has a 3 s dial bound, a 12 s
   response-header bound and a 15 s total bound, whatever the caller's
   context. A wedged host fails within 15 s.
4. **One attempt.** Neither path retries. A failed mutation reports that its
   outcome is unknown. Inspect the run before you send it again.
5. **SSH is explicit.** SSH is used only for a host with no endpoint, for an
   operation hevd does not serve, or for a dispatch host that sets
   `transport = "ssh"`. A legacy SSH dispatch call with no caller deadline is
   capped at 60 s for reads and 10 min for mutations. `ssh` itself runs with
   `BatchMode`, `ConnectTimeout=5` and `ServerAliveInterval`.

The only definitive exception: an older hevd that answers an authenticated
`404` for `/v1/dispatch/rpc` has run nothing. Auto transport then uses SSH for
that read. A host with `transport = "hevd"` refuses instead.

## Dispatch host transport

```toml
[hosts.buildbox]
ssh = "buildbox"
transport = "hevd"   # "" (auto, default), "hevd" (require endpoint) or "ssh" (legacy)
```

## Matrix

| Operation | Endpoint configured | No endpoint | Notes |
|---|---|---|---|
| `dispatch` list / show / orchestrator-notices (`hev dispatch ls`, `hosts`, `show`, notices) | hevd `POST /v1/dispatch/rpc` | SSH `hev dispatch rpc` | Read-only. The token holder gets no launch, stop or admission authority. |
| `dispatch` mutations (start, stop, say, rework, close, admission, update, orchestrator apply/control), logs, review-fetch | SSH | SSH | Follow-up: carry sender identity and an idempotency key over hevd before moving mutations. |
| `hev peers send HOST/NAME` | hevd `POST /v1/peers/enqueue` | SSH | The target must have a registered inbox. hevd never pastes into a terminal. |
| Dispatch reply notifications (native engine) | hevd enqueue | SSH | |
| `hev peers ls --everywhere`, `read`, remote inbox peek, chat relay | SSH (30 s per host) | SSH | Follow-up: read-only peers inventory endpoint. |
| `hev nodes join`, `hev cluster` invitations, host enrollment | SSH (enrollment) | SSH | Enrollment runs before the hosts share hevd trust. |
| Git fetch/push, admission clones | git over SSH or HTTPS | same | `GIT_SSH_COMMAND=ssh -o BatchMode=yes`. |
| SWIM membership, cluster counters | hevd memberlist (encrypted gossip) | n/a | Never SSH. |

## tmux

Back-of-house runs, orchestrators and supervisors do not use tmux on Unix
(RFC 0020, #403). Liveness is the supervisor's process record
(`supervisor.json`, PID and kernel start identity). Supervisors, orchestrators
and workers start without `TMUX` or `TMUX_PANE`, so a worker's
`tmux kill-server` cannot address the caller's server. No run owns a tmux
server, so it cannot end another run either. Front-of-house sessions, the
picker and `hev peers` discovery of tmux panes are unchanged. Windows has never
used tmux for back of house.

A worker still inherits `TMUX_TMPDIR` and can reach the host's default tmux
socket. That is deliberate for now: local `hev peers send` to a front-of-house
pane on the same host goes through tmux. A per-run socket directory is a
follow-up once local front-of-house delivery goes only through inboxes.
