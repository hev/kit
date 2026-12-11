# Sandbox runner image

Build from the kit repository root (Linux amd64 only):

```sh
docker build --check -f docker/sandbox-runner/Dockerfile .
docker build --platform linux/amd64 -f docker/sandbox-runner/Dockerfile \
  -t hev-sandbox-runner:local .
```

For a separately authorized publication, use the operator's existing private ECR
repository and a release-specific tag. This run does not publish or deploy:

```sh
export AWS_REGION=us-east-1
export ECR_REGISTRY=ACCOUNT.dkr.ecr.us-east-1.amazonaws.com
export RUNNER_REPOSITORY=kit-sandbox-runner
export RUNNER_TAG=REVIEWED_GIT_SHA
aws ecr get-login-password --region "$AWS_REGION" |
  docker login --username AWS --password-stdin "$ECR_REGISTRY"
docker tag hev-sandbox-runner:local "$ECR_REGISTRY/$RUNNER_REPOSITORY:$RUNNER_TAG"
docker push "$ECR_REGISTRY/$RUNNER_REPOSITORY:$RUNNER_TAG"
aws ecr describe-images --repository-name "$RUNNER_REPOSITORY" \
  --image-ids imageTag="$RUNNER_TAG" --query 'imageDetails[0].imageDigest' --output text
# Set RUNNER_IMAGE to registry/repository@sha256:... in layer-pro's renderer.
```

The image compiles kit and installs Firecracker **v1.11.0**, with the release
archive's SHA-256 pinned in the Dockerfile. Snapshot producers must use the same
Firecracker version, CPU compatibility, and guest protocol as the runner. Verified
snapshots contain their own Firecracker executable; installing a host binary does
not override that executable or make snapshots from other versions compatible.

## Deployment contract

This matches `layer-pro/infra/karpenter/kit-sandbox-runner/runner.yaml`:

- `command: [hev, daemon]`, `args: [--config, /etc/kit/config.toml]`; the image's
  exec-form entrypoint also runs hev as PID 1 without a shell.
- ConfigMap at `/etc/kit` may contain just `driver = "sandbox"`. Defaults are
  `listen = "0.0.0.0:8080"`, `scratch = "/scratch"`, `drain_timeout = "100s"`.
  Set these top-level TOML fields to override them. Drain must be positive and
  at most 100 seconds; use a short value for tests. Scratch must be an absolute
  path at most 40 bytes long, to leave space for Firecracker Unix sockets.
- Linux amd64 metal node, privileged root, writable `/dev/kvm`, writable scratch
  volume (the manifest supplies a 1000Gi emptyDir), and `TMPDIR=/scratch`.
  Guest code runs only inside Firecracker; host tmux/harnesses never run orders.
- `HEV_SANDBOX_S3_BUCKET`, `AWS_REGION` (or `AWS_DEFAULT_REGION`) and optional
  `HEV_SANDBOX_S3_PREFIX` (default `sandboxes/`). The existing S3 credential chain
  supports IRSA's `AWS_ROLE_ARN` and `AWS_WEB_IDENTITY_TOKEN_FILE`; no keys go
  into the image or guest. Regional STS and S3 connectivity are required.
- Inject `SANDBOX_RUNNER_TOKEN` from a Kubernetes Secret, or mount a token file
  and set `SANDBOX_RUNNER_TOKEN_FILE` or TOML `token_file`. The existing manifest
  does **not** yet inject this secret: authenticated endpoints fail closed until
  the operator supplies it. Env token takes precedence. Token is read at startup.
- `GET /healthz` is an unauthenticated readiness probe; initialization verifies
  KVM API, writable storage, and configured snapshot client. A dispatch can still
  fail if its snapshot is absent or inaccessible. `GET /drain` is the internal
  preStop hook. Keep these endpoints cluster-internal; the public coordinator
  uses HTTPS through a trusted ingress/proxy and authenticated POST endpoints.
  The runner itself speaks HTTP, matching the ClusterIP Service on port 8080.
- Retain `terminationGracePeriodSeconds: 110`. PreStop and SIGTERM share one
  bounded drain: stop admission immediately, let active guests finish for 90%
  of the configured deadline, then cancel/reap remaining VMs. There is no live
  VM checkpoint format here; unfinished work becomes cancelled. Golden snapshots
  stay immutable in S3. The runner exits after signal-driven drain.

## HTTP work and snapshot contract

All POST endpoints require `Authorization: Bearer <token>`. JSON is limited to
1MiB, request reads to 10 seconds, and headers to 16KiB. IDs and org IDs accept
1–128 ASCII letters, digits, `_` and `-`. Responses contain only validated ids,
status, booleans, or fixed errors; guest output and internal errors are withheld.

`POST /health` accepts `{"org_id":"org-a"}`. `POST /dispatch` accepts the
coordinator's envelope with this explicit guest work schema:

```json
{
  "org_id": "org-a",
  "id": "job-1",
  "idempotency_key": "job-1",
  "order": {
    "repo": "owner/repository",
    "base": "main",
    "profile": "default",
    "size": "standard",
    "run": {"argv": ["sh", "-c", "echo hello"], "timeout": 60}
  }
}
```

`repo` is optional (select a base snapshot); `base` defaults to `main` for a repo,
`profile` to `default`, `size` to `standard`, and guest timeout to 1800 seconds.
`run.input` may supply standard input. Guest environment injection is refused;
the runner never forwards its token, AWS credentials, or host environment.
Unknown order fields are refused. This is guest argv execution, not a host shell
or a dispatch-order Markdown parser. Provision the guest snapshot with the desired
harness and include its invocation in `run.argv`.

Snapshots and their fallbacks resolve only inside
`<prefix>/orgs/<org_id>/`. Publish snapshots using existing `hev sandbox push`
with `HEV_SANDBOX_S3_PREFIX=sandboxes/orgs/org-a/` (adjust for custom prefixes).
Local snapshot stores/registries are also separate per org. Restored VM sockets
use random private directories directly under scratch. Snapshot digests are
verified by the existing sync/runtime before activation.

Dispatch returns `running` promptly while restore/execution proceeds; retry the
same dispatch to read `completed`, `failed`, or `cancelled`. Canonical JSON order
content determines conflicts; an idempotency key cannot override `(org_id,id)`.
`POST /cancel` accepts `{"org_id":"org-a","id":"job-1"}`; another org's id
returns 404. There is no cross-org listing or inspection endpoint.

Admission is capped at 16 active jobs and 1024 identities per runner process.
Existing identities remain idempotent at the ceiling; new ones receive 503.
Status/idempotency records are in memory and reset when the pod restarts. The
coordinator must reconcile interrupted jobs before retrying on a replacement
runner. No ECR push, scale change, or EKS rollout is part of building this image.
