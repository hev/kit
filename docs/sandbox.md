# Firecracker workers (v1)

Linux amd64 hosts need read/write `/dev/kvm`, local Docker (including rootless
Docker), Python 3, curl, tar, e2fsprogs and util-linux `prlimit`. No sudo, TAP interface, host mount,
SSH agent or operator configuration is used by a guest. Use a static release
binary; development builds use `CGO_ENABLED=0 go build -trimpath -o hev ./cmd/hev`.
The image pins Alpine, direct packages, Codex 0.170.0, Firecracker 1.18.0 and
the upstream 6.1.155 kernel checksums. Go 1.24.13, Git, Python, tmux and Node
are included. Toolchains can download newer versions over the egress proxy.

```sh
hev sandbox build
hev sandbox warm --repo hev/kit --base v0.8 --dir ./kit
hev sandbox ls --json
hev sandbox exec --repo hev/kit --base v0.8 --size small -- git status
hev sandbox rm sbx-0123456789abcdef
hev sandbox prune
```

`.hev/sandbox.toml` is optional. Unknown keys are errors. Defaults:

```toml
size = "standard"        # small: 2 CPU/2 GiB; standard: 4/4; large: 8/16
idle_timeout = "5m"       # positive, at most 30m; renewed by run output/status activity
network = "egress"        # or "none"
warm_cmd = ""             # optional, executed offline from all credentials
```

`HEV_SANDBOX_DIR` overrides `~/.hev/sandboxes`. Base generations live in
`base/<profile>/`; `current`, `current-small` and `current-large` point to
independent immutable snapshots, because Firecracker cannot resize vmstate.
Warm generations live in `repos/<owner>-<repo>/<base>/current`. Hyphens in
components are doubled to keep repository keys distinct; very long keys use a
SHA-256 suffix. The pointer is
renamed only after capture succeeds and the manifest is synced. Failed captures
leave the previous pointer intact. Restores lease their generation; prune keeps
current generations, leased generations and a one-hour grace period.

Build and warm receive no operator credentials. Warm transfers a Git bundle
(maximum 48 MiB), not a host checkout/config directory. Git history is intentionally retained. Warm audits all reachable objects,
including removed files, and refuses credential patterns, SSH/private config
paths, blobs over 5 MiB, over 32768 objects or over 256 MiB expanded history.
Token-like fixtures are refused as well; use credential-free source history.
Warm commands run before identity activation. No activated VM can be captured
through the public API. The guest root is read-only; HOME, worktree, state and
temporary files are private tmpfs. Each restore receives a new `sbx-` hostname,
fresh SWIM key, host clock and 512 credited entropy bits before starting hevd.

Egress uses a guest loopback HTTP/HTTPS proxy over vsock and a bounded host
forwarder. It resolves and pins public IPs and refuses private, loopback,
link-local and metadata addresses. Ports 80, 443 and 9418 are allowed. Programs
must honor HTTP_PROXY/HTTPS_PROXY. `network="none"` exposes no host network.
There are at most 16 active VMs and 16 egress tunnels per VM. Dispatch activity renews the idle allowance; the order deadline and a 30-minute
hard run ceiling still bound total lifetime. Warm commands use the recipe
timeout as their hard build bound. Every operation has a deadline. Completion, errors and timeouts kill and reap the owned VMM,
remove its socket directory and unregister it. `prune` also removes stale
registrations left by an abruptly killed controller; Linux parent-death signals
kill its Firecracker process. Never use a global process or tmux kill command.

Configure a route on the dispatch client:

```toml
[hosts.kit-cloud]
ssh = "oven"
driver = "sandbox"   # mode = "sandbox" is also accepted
```

The target may also set its driver to enforce sandbox execution. A client
request for sandbox execution cannot silently fall back to a host process.
`hev dispatch order.md --host kit-cloud` restores a matching warm snapshot,
falling back to the base for the selected size. It injects only configured
provider/GitHub credential environment variables after activation. Host HOME,
SSH sockets, cloud credentials and local configuration stay outside the VM.
The admitted source revision is sent even when a warm cache exists. Logs and
status/report updates stream back; commits return as a bounded Git bundle and
must fast-forward the admitted worktree. Results are first validated in a
private bare repository with bounded object counts, expanded history and
materialized checkout sizes. Runtime credential values are refused. Host hooks,
filters, fsmonitor and submodule recursion are disabled during import; Linux Git
children have memory/CPU/file limits and owned process-group cancellation. Receipts include sandbox ID and restore
milliseconds. v1 includes Codex in the image; host wrappers, namespace mounts,
host shelf skills, context recipes, validators and recurring schedules are refused.

`hev sandbox ls --host oven --json` uses the existing dispatch read transport
from macOS/Windows. Local build/warm/restore return an unsupported error on
those platforms. hevd's peers inventory and dispatch list snapshots expose
`sandboxes_running` and `sandboxes` without runtime paths, PIDs or credentials.
The restricted teammate list does not reveal another owner's inventory.

Run CLI rules with `python3 scripts/test-sandbox.py ./hev`. On a KVM host,
`python3 scripts/test-sandbox.py ./hev --kvm` additionally builds into a temporary
store, warms a fixture, restores concurrent clones, verifies identity and host
status counts, runs a bounded task, refuses an overlong task and verifies zero
active VMs. Use `--store PATH` only with an already built disposable store.

For a real committed-result return and immutable-memory check, run
`HEV_SANDBOX_KVM_STORE=PATH go test ./internal/dispatch -run TestSandboxKVMCommitReturn`
with a temporary HOME and private tmux environment. It uses a shell task and a
fake runtime credential, verifies redacted output and returned commits, and
compares the snapshot memory digest before and after activation.
