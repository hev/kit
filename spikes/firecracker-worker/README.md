# Firecracker worker snapshot spike

Measured on **oven**, AMD Ryzen 9 9955HX, Linux 7.0.0-44-generic,
2026-12-09. Firecracker **1.18.0**, upstream Firecracker CI kernel **6.1.155**,
Alpine **3.22**, static `hev` built from the **v0.8 train**, source
`2e6169278e9b82a7295f249b7c1c6cf78ac1d566` (CLI version remains `dev`).
This is a standalone experiment; no kit runtime or host configuration changed.

## Reproduce

Requirements: Linux x86_64, writable `/dev/kvm`, Docker access, Go matching
`go.mod`, Python 3, curl, GNU tar/coreutils, and e2fsprogs. No sudo, host mounts,
TAP devices, host network configuration, or host daemon changes are used.
Docker access is privileged; this is a trusted developer spike. On oven,
`hev` could open KVM, get API version 12, and create a VM without sudo or kvm
group membership. If access is absent, stop: an administrator must grant
read/write KVM access using a kvm group membership plus a fresh login, or an ACL.
The scripts do not change device permissions.

```sh
# Choose a NEW scratch directory. Build refuses an existing one.
bash spikes/firecracker-worker/build.sh "$SCRATCH"
# Wait for build.sh to finish before starting bench.py.
timeout 240 python3 spikes/firecracker-worker/bench.py "$SCRATCH" "$EVIDENCE_2"
timeout 240 python3 spikes/firecracker-worker/bench.py "$SCRATCH" "$EVIDENCE_4" --cpus 4 --ram 4096
python3 spikes/firecracker-worker/verify.py "$EVIDENCE_2/results.json" "$EVIDENCE_4/results.json"
python3 spikes/firecracker-worker/verify.py
# Remove only your own SCRATCH directory when finished with its build artifacts.
```

The build pins the Alpine base digest, direct package versions, Firecracker
binary hash and kernel hash; `evidence/packages.txt` records all installed
versions. APK availability still depends on Alpine's repositories; archive
those packages for long-term rebuilds. Filesystem UUIDs/timestamps and package
repository metadata mean this is a reproducible recipe, not a bit-identical
rootfs. Build manifests record hashes of both guest source files and artifacts.
Guest rootfs is read-only; `/run`, guest HOME, dispatch worktrees and `/tmp` are
private tmpfs. No model credentials, subscriptions, operator config or SSH keys
are copied into the image. Git, Python, certificates and tmux are included.

## Image and capture measurements

MB means decimal bytes / 1,000,000; allocated bytes use `stat.st_blocks * 512`.
[Final build manifest](evidence/build.json): rootfs **268.435 MB logical /
109.662 MB allocated**, static hev **41.177 MB**, kernel **44.278 MB**, VMM
**3.922 MB**. Initial rootfs recipe build took **32,180.457 ms**
([initial manifest](evidence/initial-build.json)); final cache-warm rebuild took
**2,362.587 ms**. Build time includes Go build, Docker build/export and ext4
creation; excludes kernel/VMM downloads and final hashing.

| Actual measurement | 2 vCPU / 2 GiB | 4 vCPU / 4 GiB |
| --- | ---: | ---: |
| Cold VMM spawn → init ready (ms) | 1,093.698 | 1,070.468 |
| Cold VMM spawn → dispatch-ready hevd (ms) | 1,341.754 | 1,269.226 |
| Pause + full capture API completion (ms) | 1,004.932 | 1,216.772 |
| Full memory file (MB, logical and allocated) | 2,147.484 | 4,294.967 |
| Full vmstate (MB) | 0.026684 | 0.050906 |
| Pause + immediately following diff capture (ms) | 2.143 | 2.360 |
| Diff memory file allocated (MB) | 0.520192 | 0.458752 |

Snapshot capture includes pause and snapshot API calls; resume follows the timed
interval. No host `fsync`/durability guarantee is included. Cold boot has one
control run per size, separate from golden capture. This is a lightly sampled
spike on a shared host, not a cold-disk or tail-latency service guarantee.

## Warm restore measurements

Five sequential restores per size from one immutable full snapshot, with warm
host page cache. All times start immediately before `LoadSnapshot`; VMM process
and API socket startup are outside the restore interval. Cold measurements
include process startup. p50/p95 use nearest rank; with five samples p95=max.
Guest polling resolution is approximately 5 ms, and hevd checks launch real CLI
subprocesses. No dropped-cache, UFFD restore, or durable-write benchmark is claimed.

| Milestone (ms) | 2 vCPU p50 / p95 / max | 4 vCPU p50 / p95 / max |
| --- | ---: | ---: |
| LoadSnapshot + explicit Resume API completion | 4.559 / 5.239 / 5.239 | 3.790 / 4.119 / 4.119 |
| Guest vsock ping response | 13.327 / 14.973 / 14.973 | 12.620 / 13.689 / 13.689 |
| Fresh hevd + reseeding + dispatch capacity | 304.963 / 342.628 / 342.628 | 243.214 / 251.757 / 251.757 |

Raw trials, status payloads, identities, task output and cleanup:
[2-vCPU JSON](evidence/final-2cpu-2048m/results.json),
[4-vCPU JSON](evidence/final-4cpu-4096m/results.json), with serial logs beside each. Serial logs redact scratch paths and normalize
trailing whitespace; measurement JSON retains the recorded numeric values.
Earlier exploratory and failed attempts are preserved separately, not mixed into
these percentiles.

## Clone safety, bounded task, OOM and scale to zero

The golden snapshot has an initialized vsock listener but **no hevd process,
SWIM node, worker identity or ring key**. Host activation injects a UUID worker
name, 512 fresh entropy bits (credited through RNDADDENTROPY), and wall-clock
time. Guest sets hostname and clock, generates a fresh ephemeral ring key and
writes config in private tmpfs before starting the full `hev daemon`.
Readiness requires `hev cluster status --json` to report the assigned self,
running membership and loaded key, plus `cluster ls` advertising dispatch=true,
cap=1. Repeated activation and tasks before activation are refused by the agent.

Each final run restores **two concurrent VMs from the same golden memory and
vmstate files**. JSON records two distinct names reported by live SWIM members,
with isolated private state. Each guest uses a loopback-only test ring; cross-VM
gossip, shared production ring credentials and remote dispatch routing are not
exercised. Reusing a snapshot with an already running hevd is unsupported here.
Do not infer unique kernel boot IDs or application sessions from unique workers.

A restored VM streams Git version, member facts and a bounded shell task over
vsock, then executes a real `hev dispatch` lifecycle against a local Git clone.
The `codex` executable is explicitly a deterministic shell shim printing
`dispatched-bounded-task`; its trace is returned to the host and dispatch status
is `done`. This proves execution and dispatch plumbing without invoking a model.

The other concurrent VM exhausts RAM using a sacrificial allocator. In both
sizes it exits **-9**, with guest kernel `Out of memory: Killed process` evidence;
the VM's PID 1 survives. Host `/proc/vmstat` oom_kill remains **0 → 0**, host
memory samples remain available, the sibling responds afterward, and teardown
records **0 Firecracker processes**, **0 owned processes alive**, removed scratch
files/sockets, and **0 TAP devices created**. No other process is killed.
SIGTERM triggers cleanup; SIGKILL cannot offer that guarantee. Build artifacts
are intentionally retained only until their caller removes the build directory.

## Full vs diff, UFFD, and shared rootfs

The full snapshot is directly restorable and uses Firecracker's private file
mapping: concurrent clones share clean page-cache pages, with private dirty RAM.
The same read-only ext4 is shared safely; each guest's writable working state is
in its own tmpfs. This avoids copying a rootfs for every worker. A writable disk
would instead require a separate reflink/device-mapper clone per VM; never share
a writable ext4 between clones. Neither writable-disk CoW nor UFFD was benchmarked.

The measured diff is an almost idle immediate delta after the full capture;
its logical length still equals guest RAM. Its small allocated size and short
capture time are **not** a standalone restore result: overlay/rebase its dirty
pages onto the correct base before restoring. UFFD could fetch pages lazily from
remote storage, but adds a bounded pager, cache, failure handling and page-fault
latency. Prefer the tested full File backend plus shared read-only rootfs for
this worker. See upstream [snapshot support](https://github.com/firecracker-microvm/firecracker/blob/v1.18.0/docs/snapshotting/snapshot-support.md).

## AWS / EKS path and cost projection (not measured on AWS)

Run a host worker controller in a dedicated Karpenter Spot NodePool constrained
to compatible x86_64 `.metal` instances with KVM. Schedule on queue demand;
scale worker pods to zero when empty; use `consolidationPolicy: WhenEmpty` and
`consolidateAfter: 30s`. Karpenter's controller and queue scaler must remain on
separate capacity (for example Fargate). The controller starts bounded VMMs with
KVM access, private scratch, and production jailer/cgroup limits. Handle Spot
termination by returning unfinished jobs to the queue. This spike does not
provide a Kubernetes runtime integration or production jailer setup.

Store signed/encrypted golden artifacts in S3; download and verify once to local
NVMe per host, then restore from its page cache. NVMe is ephemeral and loses its
cache when the host disappears. EBS retains cache across hosts but bills while
idle, adds attachment/AZ constraints, and page faults depend on its I/O capacity.
S3 is durable but not directly a File backend; staging and bare-metal provisioning
are additional startup costs, not included in oven's warm restore numbers.
Re-capture the golden snapshot on each target CPU/AMI/Firecracker combination:
**oven's AMD vmstate is not promised portable to an AWS Intel/AMD instance**.

Concrete planning example, **assumptions rather than a Spot quote**: at **$1 per
metal host-hour**, a 60-second job costs **$0.01667** with one job per host or
**$0.001042/run** at 16 concurrent jobs (ignoring provisioning). Assuming 180
seconds host provisioning plus a 30-second empty delay, one 60-second wave
costs **$0.075/host**, or **$0.004688/run** for 16 jobs. Substitute live regional
Spot price P into `P * (provision + work + empty_seconds) / 3600 / jobs`.
No metal boot-time estimate is presented as a measurement.

Worker compute becomes **$0 idle** after nodes terminate; the service does not.
At the published S3 Standard example rate **$0.023/GB-month**, the measured
2-vCPU memory+vmstate+rootfs+kernel bundle (2.460224 GB) projects **$0.05659/month**
(excluding requests, copies and transfer). At gp3's example **$0.08/GB-month**,
a provisioned 10-GB cache projects **$0.80/month**, even idle. EKS standard
support control plane costs **$0.10/hour**, approximately **$73/month** at 730
hours, plus controller capacity, queue, logging and networking. Avoid an idle
NAT gateway if pursuing minimal idle spend. Prices and sources checked
2026-12-09: [Karpenter disruption](https://karpenter.sh/docs/concepts/disruption/),
[AWS S3 cost example](https://docs.aws.amazon.com/solutions/latest/prebid-server-deployment-on-aws/cost1.html),
[EBS pricing](https://aws.amazon.com/ebs/pricing/),
[EKS pricing](https://aws.amazon.com/eks/pricing/).
