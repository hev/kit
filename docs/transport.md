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
   operation hevd does not serve (decided by operation class before any
   network call, see the matrix), or for a dispatch host that sets
   `transport = "ssh"`. A legacy SSH dispatch call with no caller deadline is
   capped at 60 s for reads and 10 min for mutations. `ssh` itself runs with
   `BatchMode`, `ConnectTimeout=5` and `ServerAliveInterval`.

The only definitive exception: an older hevd that answers an authenticated
`404` for `/v1/dispatch/rpc` has run nothing. Auto transport then uses SSH for
that read. A host with `transport = "hevd"` refuses instead.

## Configuring endpoints

Endpoints are configured with `hev peers hosts`, which writes one file per
host, `~/.hev/peers-hosts/NAME.toml` (mode 0600), beside `config.toml`. The
older inline `[peers.hosts.NAME]` table still works; a host in both places is
a configuration error, not a choice.

On the target (once, by its operator):

```toml
# ~/.hev/config.toml on oven, then restart hevd
[peers]
listen = "100.x.y.z:7790"   # tailnet address; never a public interface
token  = "..."              # 32+ random characters
```

On each caller:

```sh
hev peers hosts set oven --url http://oven.tailnet:7790 --token-file - < token-file
hev peers hosts check oven          # hevd only, never SSH; bounded
hev peers hosts ls                  # never prints a secret
```

With only `url` and `token`, the endpoint serves reads, peer sends and
inventory; dispatch mutations stay on SSH. To move mutations, issue a grant
credential on the target and add it on the caller:

```sh
# on oven (an admin step; today over SSH):
hev nodes accept ...                  # once: the caller's grant, e.g. "laptop"
hev nodes hevd-token laptop --out -   # pipe, never a terminal
# on the caller:
... | hev peers hosts set oven --grant-file -
```

A dispatch host whose SSH alias is not its endpoint name sets `endpoint`:

```toml
[hosts.win-oven]
ssh = "hev@100.107.229.73"
endpoint = "win-oven"
transport = "hevd"   # "" (auto, default), "hevd" (require hevd) or "ssh" (legacy)
```

An endpoint with a bad URL, a token shorter than 32 characters, a malformed
grant, unknown keys or a file other users can read is refused with an error
that names no secret; the host is not sent to SSH.

## Dispatch mutations over hevd

### Identity

hevd adds no token authority of its own for dispatch. The listener token says
"a configured peer"; it is enough for reads, peer enqueue and inventory and
for nothing else. A mutation also presents a **grant credential**
(`X-Hev-Grant`), which is a second key on an existing `hev nodes` grant: the
target keeps only its SHA-256 in that grant's access record, `hev nodes
hevd-token` rotates it, and removing the grant revokes it with the SSH key.

hevd runs the request as `hev dispatch rpc --node GRANT_ID` with
`SSH_ORIGINAL_COMMAND="hev dispatch rpc"`: the same forced command, the same
`HandleGrant` and the same rules as the grant's SSH key. Sender and
requested_by are the grant's name; the grant may act only on runs it started;
repository admission needs the grant's `repos` capability. hevd strips
`HEV_ORCHESTRATOR`, `HEV_REQUESTED_BY`, `PEERS_FROM`, `TMUX` and any
inherited `SSH_ORIGINAL_COMMAND` from the child.

The body is `dispatch.HEVDGrantBody`, decoded with unknown fields refused:
action, name, workspace_name, order, note, superseded_by, url, level,
halt_timeout, mirror_snapshot, caller, and trace provenance. Transfer, cap,
workspace, namespace, harness wrapper, config path, orchestrator, parent,
forward, scope owner, admission probes, validation records and resolve are
not fields, so they are refused (400), not dropped. A `sender` or
`requested_by` other than the grant's name is refused (403).

Grant names cannot contain `:`, so no grant can act as `local:USER`. Runs
started over the owner's unrestricted SSH (`sender = local:USER`) are
therefore not reachable through a grant: stop, say or close them over SSH
(`transport = "ssh"`), or start runs over hevd so the grant owns them.

### Idempotency

Every hevd mutation carries `Idempotency-Key: ik_<32 hex>`, fresh per call.
The target (`internal/peers/idempotency.go`, `~/.hev/hevd/idempotency/`):

- writes the key, the grant and a SHA-256 fingerprint of the grant ID and the
  exact body, fsync'd, **before** the mutation starts;
- returns the recorded result for an exact replay (`Idempotent-Replay: true`);
- refuses the same key with a different body or grant (409);
- answers `202` (outcome unknown) for a key still running or left pending by
  a hevd that stopped mid-mutation, and never runs it again;
- runs the mutation on its own context (10 min bound), detached from the HTTP
  request, so a client timeout cannot cut a launch in half; the reply waits
  at most 10 s;
- keeps records 24 h and at most 1024; finished records past the cap are
  pruned oldest first, and a store full of unfinished ones refuses new
  mutations (503) before recording anything; at most 16 run at once (503).

The client makes one attempt. A refusal (4xx, 503) or a connection that never
opened is definitive: nothing ran. Anything else (timeout after connecting,
5xx, 202, an unreadable reply) is `outcome unknown`: the error names the key
and says to inspect with `hev dispatch show NAME`. Nothing resends it, over
hevd or SSH.

## Matrix

| Operation | Endpoint with grant | Endpoint, no grant | No endpoint | Notes |
|---|---|---|---|---|
| `dispatch` list / show / orchestrator-notices / logs / review-fetch (no bundle) | hevd (token) | hevd (token) | SSH | Read-only; the token grants no mutation. |
| `dispatch` start, say, stop, close, steer | hevd (grant, idempotent) | SSH | SSH | As the grant: own runs only; no redirect steer. |
| `dispatch` admission add / remove / ls | hevd (grant, idempotent) | SSH | SSH | Needs the grant's `repos` capability. |
| start with a repository transfer, orchestrator or forwarded/delegated start, say `--resolve`, rework `--from-validation` | SSH | SSH | SSH | Owner authority; a grant cannot carry it. `transport = "hevd"` refuses. |
| rework, retry, amend, adopt, clean, validate | SSH | SSH | SSH | Relaunch and repair are owner actions in the grant model. |
| update, update-hold, secrets-summary | SSH | SSH | SSH | Owner actions. |
| orchestrator apply / pause / resume / retire / wake, notice ack | SSH | SSH | SSH | The orchestrator identity is delegation authority that a grant does not hold. |
| review-fetch with a bundle | SSH | SSH | SSH | Bulk git transfer, like git itself. |
| `hev peers send HOST/NAME`, dispatch reply notifications | hevd enqueue | hevd enqueue | SSH | Needs a registered inbox; hevd never pastes into a terminal. |
| `hev peers ls --everywhere` | hevd `POST /v1/peers/inventory` | hevd inventory | SSH | Hosts in parallel; each row has `source` and `elapsed_ms`. |
| `hev peers read HOST/NAME`, `wait`, remote inbox peek, chat relay | SSH | SSH | SSH | Follow-up below. |
| `hev peers hosts check` | hevd only | hevd only | refused | Never SSH. |
| `hev nodes join`, invitations, `hev nodes hevd-token` | SSH (enrollment/admin) | same | same | Runs before hevd trust exists. |
| Git fetch/push, admission clones | git over SSH or HTTPS | same | same | `GIT_SSH_COMMAND=ssh -o BatchMode=yes`. |
| SWIM membership, cluster counters | hevd memberlist | n/a | n/a | Never SSH. |

`transport = "hevd"` on a dispatch host turns every "SSH" cell in the first
two endpoint columns into a refusal that names the operation; nothing goes
over SSH for that host.

### Bounds

| Call | Bound |
|---|---|
| hevd request (client) | 3 s dial, 12 s response header, 15 s total; one attempt |
| hevd dispatch read (target child) | 10 s |
| hevd mutation (target child) | 10 min, detached; reply waits 10 s |
| hevd inventory (target child) | 8 s |
| SSH dispatch RPC without a caller deadline | 60 s reads, 10 min mutations; `ConnectTimeout=5`, `ServerAliveInterval=5`, `ServerAliveCountMax=1` |
| SSH peers call | 30 s (`PEERS_SSH_TIMEOUT`); `ConnectTimeout=5` |
| Enrollment SSH | `EnrollTimeout` |

Measured on mini (2026-12-05): a refused endpoint fails in 0.07 s, a
blackholed one in 3.0 s (dial bound) and one that accepts and never answers
in 12.0 s (header bound); `hev peers ls --everywhere` across all three took
12.2 s in parallel. Before, a blackholed SSH host cost 5.1 s
(`ConnectTimeout=5`) per call, and `ls --everywhere` paid each host's 30 s
SSH bound in sequence.

### Remaining SSH, and why

- Owner-authority dispatch (rows above): needs the owner's unrestricted SSH
  identity. Moving it needs an owner credential class on hevd, which is a new
  authority, so it is left for a decision rather than invented here.
- `peers read`/`wait` capture a pane's screen; inbox peek and chat relay run
  the remote `peers` CLI. They need a read-only screen/inbox endpoint with its
  own exposure review.
- Enrollment, `hev nodes hevd-token` and git: explicitly SSH, bounded.

## Rollout to mini, oven and win-oven

State on 2026-12-05: no host has a `[peers]` listener, so every host is on
SSH, and win-oven's SSH timed out during the check. Each step below edits a
host's live config or restarts its hevd, so it needs the operator's go-ahead;
none is automated.

1. Update each host to an edge build containing this change
   (`hev update --channel edge`). Grant requests need the new hevd on the
   target; reads and inventory need #420 or later.
2. On each target, add a listener on its tailnet address and restart hevd:
   `[peers] listen = "TAILNET_IP:8789"` and a fresh 32+ character `token`
   (generate it on the host; keep it in the 0600 config only).
3. On each caller (laptop, mini, oven), for each target:
   `hev peers hosts set TARGET --url http://TAILNET_IP:8789 --token-file -`,
   then `hev peers hosts check`. In `dispatch.toml`, give win-oven
   `endpoint = "win-oven"` (its `ssh` is an address).
4. For mutations, on each target issue a grant for each caller that does not
   have one (`hev nodes invite`/`accept`; an SSH admin step), then
   `hev nodes hevd-token CALLER --out FILE`, move FILE to the caller privately
   and `hev peers hosts set TARGET --grant-file FILE`.
5. Once `check` passes everywhere, set `transport = "hevd"` on hosts that
   should never use SSH for these operations.

Verified locally with the real binaries (2026-12-05): a target running
`hev daemon --peers-only` with a loopback listener and a minted grant, and a
caller configured only through `hev peers hosts set`. `hev dispatch hosts`,
`ls --live`, `say` and `stop` on the grant's run went through hevd with no
ssh call; `say` to a `local:hev` run was refused ("not owned by laptop");
`rework` went to SSH by operation class; the daemon log held no token.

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
