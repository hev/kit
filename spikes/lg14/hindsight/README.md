# Pinned Hindsight CPU preparation — failed synthetic smoke

Real upstream **retain failed**. Recall was not run; there is no ranking,
comparative score, p95 query measurement or promotion. This spike changes no Kit
product code and does not consume unmerged pilot #495. Draft PR #497 belongs to
owners for merge; independent acceptance remains separate.

## Frozen sources and installed artifacts

Authoritative upstream: https://github.com/hindsightai/hindsight (the Vectorize
URL redirects there), MIT, version 1.3.2, revision
`0f6f5c64c610a8e04bb2248c53fc28e038eb5f15`. `upstream.lock.json` hashes the license,
source and frozen `uv.lock` (full dependency graph and distribution hashes).
Fixture v2 is read-only at `34afc5386161c49dc32e7fd5b74a9819ac290415`;
protocol, boundary and comparison manifest hashes are recorded. Earlier v1
`5dab217bbaaea998da2b12869df405dd0f750006` evidence is historical.

`runtime.lock.json` records installed package versions, interpreter/image hashes,
all downloaded model/tokenizer/config artifact SHA256s, licenses and upstream
prompt/config source hashes. All three frozen model sets loaded locally in
float32, CPU, one Torch thread, seed 0, no remote code:

| Stage | Repository | Immutable revision | Measured capability |
| --- | --- | --- | --- |
| Generation | Qwen/Qwen2.5-0.5B-Instruct | 7ae557604adf67be50417f59c2c2f167def9a775 | Weights/tokenizer loaded; generation not executed |
| Embedding | sentence-transformers/all-MiniLM-L6-v2 | 1110a243fdf4706b3f48f1d95db1a4f5529b4d41 | One real mean-pooled, normalized embedding, 3 tokens |
| Reranker | cross-encoder/ms-marco-MiniLM-L-6-v2 | 233902d25c440f23af6f7d6e94d2946bac0bee0a | Weights/tokenizer loaded; scoring not executed |

The Hub metadata reports Apache-2.0 for each model. Generation LICENSE and all
model cards are retained with the owned downloads. No installed capability or
parity is inferred merely from repository metadata.

## Owned setup, resource limits and reproduction

Measured host: Linux x86_64, AMD Ryzen 9 9955HX, 32 logical CPUs, 63,875,903,488
bytes total RAM, 49,110,528,000 available, 1,236,047,413,248 free disk bytes.
DRI devices exist; no GPU was used or assumed supported. Python 3.14.7, uv 0.12.9,
Docker 29.8.2 rootless. No shared service/model/port/config was changed.

Predeclared budgets: provision <=600s, 2 CPU equivalents/8 GiB RAM, owned disk
<=12 GiB; runtime workload <=180s, concurrency 1, no model retries, <=32 admitted
calls, <=8192 aggregate input and <=2048 reserved output tokens, <=512 output per
call. Each ingest/query phase also reserves <=8192 combined input/output tokens,
including prompts, embeddings, reranking and failures. Overflows fail, never
truncate. Retain/query deadlines are 60s/30s. Paid spend is zero.

Installation took 131.93s, peaked at 2.2 GB RAM; model downloads took 104.51s and
1,183,039,528 bytes. Owned runtime measured 3,270,441,498 bytes after preparation.
Package installation used systemd CPU/memory/time limits and an owned uv cache;
model downloads additionally capped at 2 GiB/300s, watchdog 320s, no retries.
The 12 GiB provision disk limit was a measured planning limit, not an OS quota.

Commands used (run from repo root, expand absolute paths for systemd):

```sh
python3 spikes/lg14/hindsight/setup.py ../hindsight-upstream
UV_CACHE_DIR="$PWD/../local-runtime/uv-cache" \
UV_PROJECT_ENVIRONMENT="$PWD/../local-runtime/venv" \
uv sync --project ../hindsight-upstream --frozen --package hindsight-api --python 3.14.7
python3 spikes/lg14/hindsight/provision_models.py ../local-runtime/models
python3 -m unittest discover -s spikes/lg14/hindsight -v
python3 spikes/lg14/hindsight/run_isolated.py \
  --runtime ../local-runtime --checkout ../hindsight-upstream \
  --output ../local-runtime/attempt-8
```

The exact executed Docker argv and script hashes are in `smoke-evidence.json`.
Do **not** rerun that command to seek green: it is failed evidence and final code
refuses another model admission in that runtime. Reproduction requires a fresh
owned runtime and an independently authorized diagnostic, not comparison tuning.
The owned sibling checkout/venv/models remain available as evidence, not services.
The helpers expect the recorded Linux interpreter path and locally cached image
ID. On another host, missing image/interpreter must be reported or pinned in a
new manifest; no tag or runtime fallback is automatic.

Rootless container setup needs public source/runtime directories and files
readable/traversable by its mapped nonroot UID. Only these owned public artifacts
were made readable. The output directory is writable by that UID and contains
synthetic diagnostics only. An owned passwd/group bind supplies the nonroot
Postgres user; it changes no host users. Executable tmpfs mounts are required
because pg0 unpacks the bundled PostgreSQL binaries there.

The Docker workload has no external network (only private `lo`), no published
ports, read-only source/runtime, 2 CPU quota, 8 GiB memory with no extra swap,
128 PIDs, no capabilities, and two 2 GiB ephemeral tmpfs filesystems. Model/API/DB
ports bind only its private loopback and are allocated dynamically. Each question
gets a new container/process/database. A host watchdog stops/removes only its
UUID-named container; launch/collection/cleanup have separate bounded grace.
Final helpers also impose 16 MiB/file limits, cumulative workload time across
startup diagnostics, stop after a previous model admission, and latch the first
gateway failure. Those final hardenings were syntax/unit checked, not subjected
to another inference attempt. Executed-source snapshots are retained outside git.

Teardown observed: bank deletion succeeded, upstream exited 0, model process
terminated, pg0 stopped, container removed with its DB/tmpfs. `docker ps -a
--filter label=owner=lg14-hindsight` returned no rows. No persistent DB volume or
network was created. Retained downloads/cache may be removed only from the owned
`../local-runtime` after evidence custody; never prune Docker or shared caches.

## What failed, measured accounting and limitations

Startup diagnostics are all retained by name in `smoke-evidence.json`:
`attempt-1` container execution permission; `attempt-2/3` source permissions;
`attempt-4` noexec tmpfs; `attempt-5` missing UID name; `attempt-6` pg0 returned a
null URI (fixed using explicit launched local user/database/port);
`attempt-7` upstream rejected default chunk size 3000 with output cap 512.
These failed checks did not run retain/recall or make model requests. They were
repaired by explicit environment/config changes, not repeated unchanged.

`attempt-8` is the **one real upstream retain attempt**. The only input was
bundled exposed synthetic text, including two identical occurrences. Smoke-only
chunk size 128 satisfies upstream validation; it is a disclosed configuration
change, not a parity attestation or fixture change. Worker disabled; extraction
still uses the real upstream default concise prompts and retain pipeline.

Real upstream startup performed one embedding of `test`: 3 tokenizer tokens,
0.04820s, 384 dimensions. Three document extraction requests reached the gateway,
with prompt lengths 3756, 3757 and 3757. The first reserved 512 output tokens,
then failed closed because this greedy Transformers server cannot enforce
OpenAI `json_schema`. Subsequent requests were denied before inference because
4268 + 4269 > the 8192 ingestion phase cap. Each upstream call logged **one
attempt**, no SDK retry. The subsequent documents are separate extraction calls,
not retries of the same document. Generation/rerank inference counts are zero;
no fabricated outputs were supplied to upstream.

Retain returned HTTP 500 in 0.60913s; query n=0, p95=null. Raw elapsed workload
14.49097s, cgroup CPU 13.494334s, peak memory 3,363,557,376 bytes; no OOM events.
Cumulative startup/workload durations are in the evidence. Gateway reservations:
3759 input tokens including startup, 512 output tokens reserved; **actual model
inference consumed only the 3 embedding input tokens, zero generation output**.
Denied prompt tokens are reported separately and are not free completed work.
Local CPU price/energy cost is unknown/null; paid API spend is known zero.

Pinned prompt/config **source** hashes are retained; exact assembled rejected
request bodies were not captured. Final code adds request capture for future
independently authorized diagnostics. Generic `runner.py` legacy null accounting
fields remain unqualified until reconciled with the gateway ledger; use the
explicit measured accounting object in `smoke-evidence.json`, not its legacy
list of preflight gaps. No reader/judge/QA, sealed cases, tuning or published-score
performance inference was used.

Smallest isolated free alternatives, **not executed**: add a pinned CPU
schema-constrained decoder supporting this tokenizer, or a pinned llama.cpp build
and independently hashed conversion of the same weights. Neither is installed
or asserted compatible. Converting to quantized weights would require an explicit
new parity manifest (the fixture freezes float32/no quantization). It would not
alone fix three default extraction prompts exceeding the aggregate cap. A single
session diagnostic could isolate decoder compatibility but changes the smoke and
cannot establish full-corpus parity. No budget/model expansion is authorized here.

## Evaluation boundary and standing halt

The adapter rejects extra metadata and future sessions; retains dates and local
zero-based occurrence handles, and maps real ranked fact provenance to at most
ten distinct session positions. Unit tests verify plumbing, not actual upstream
dedup/occurrence behavior. Equal complete facts/models/budgets, time cutoff,
source mapping and actual full-corpus token accounting must be independently
validated before eligibility. Smoke cannot satisfy those gates. No labels, gold,
source IDs, sealed cases, private data or cross-question state entered upstream.
A separate adapter may consume the pilot only after owner merge, pinning its
actual merged revision. No copying, editing or running the unmerged pilot.

HALT routine hill climbing/promotion on full paired dev complete evidence
recall@5 deficit >=10pp to matched Hindsight/hybrid, two non-improving rounds,
leakage/fabricated proof/broken parity/severe control regression. Tiny fixtures
trigger investigation only. Freeze candidate/scorer/corpus/baselines; send counts,
uncertainty and examples to lyr. Here: one ingest failure, zero scored pairs,
no uncertainty interval/wins/losses; parity remains unresolved and halted.

Require a fresh independent adversarial hev review run plus independent validator;
challenge graph value and favored diagnosis, blind-review paired wins/losses,
audit input/ingest/mapping/truncation/time/scorer/errors/model-budget parity;
isolate via oracle evidence, graph-off, shuffled-edge and strong simple controls.
Competing hypotheses/falsifiers: occurrence collapse (duplicate-provenance test),
extraction loss (oracle evidence), graph adds no value (matched hybrid controls),
resource/protocol mismatch (decoder compatibility and measured aggregate prompt
accounting). Current evidence establishes local protocol blockers only, not a
graph-quality diagnosis. Only low-cost isolated diagnostics while halted; resume
bounded experiments only after independent challenge, reproducible isolated cause,
distinct predicted fix and predeclared success/rollback. Stay halted on unresolved,
exhausted or sealed misses; no test retuning/spend expansion.

### Dispatcher-requested offline diagnosis (no rerun)

```sh
python3 spikes/lg14/hindsight/diagnose.py
# Inspect the measured refusal, frozen script/config hashes and ledger:
python3 -m json.tool spikes/lg14/hindsight/smoke-evidence.json
python3 -m json.tool spikes/lg14/hindsight/runtime.lock.json
```

Per-document prompt lengths above are **actual tokenizer counts on received
requests**, not estimated tokens and not tokens processed by generation. The
first two maximum reservations are (3756+512)+(3757+512)=8537 >8192. All three
prompts alone total 11270; with three maximum output reservations they total
12806. The startup embedding is a separately recorded 3 tokens. Actual generation
input/output consumption remains zero because all generation calls were refused.
This arithmetic diagnoses this configured synthetic request; it is not a bound
for every corpus or a performance result. Decoder mismatch evidence is the
explicit gateway refusal in the ledger and its source hash in the pre-run manifest.

Minimal **proposals for independent review**, not asserted working fixes: pin a
schema-constrained CPU decoder using the same exact float32 model/tokenizer,
then validate its response-schema contract offline. To address repeated prompt
cost without changing caps/models/facts, investigate an upstream-supported shorter
custom extraction prompt or shared batch with complete per-occurrence provenance.
Neither has been implemented or shown compatible; any prompt/batching change must
be frozen in a new runner manifest before one newly authorized isolated diagnostic,
with exact tokenizer accounting and independent challenge of extraction loss and
source mapping. No known complete parity-preserving fix is established here.
Increasing caps, dropping duplicate occurrences, truncating context, changing
models/quantization, or counting cached prompts as zero would not meet this order.
Success must be predeclared as schema-valid real retain+recall with every input
occurrence preserved within unchanged aggregate caps; rollback/stop on any
schema/provenance/accounting failure. Remain halted pending independent review
and validator; do not execute these proposals from this handoff.

### Round074 offline safety rework (runtime remains halted)

The independent FAIL at `4f07128913e2e20f413ba0cefc04c9f1aad7b86c`
identified launcher watchdog, setup retry and empty-manifest defects. The launcher
now starts an independent host timer before Docker launch, kills the uniquely
named workload at expiry, bounds diagnostic commands by the same deadline and
force removes before returning. Cleanup has a separate <=2s Docker control-plane
bound; Docker daemon unresponsiveness remains an explicit cleanup failure, never
success. The timer cannot guarantee kernel/daemon responsiveness. Missing exit
status and failed removal fail closed. An atomic persistent admission marker and
any prior pre-run/execution record prohibit setup retries even without a ledger.
The marker is never automatically cleared. Both launcher and gateway validate
all three pinned model entries, required artifacts, sizes and content hashes
before any runtime import/load. No existing attempt is executed by these tests.

Offline reproduction from repository root (standard library only):

```sh
python -m unittest discover -s spikes/lg14/hindsight -p 'test_*.py' -v
python spikes/lg14/hindsight/diagnose.py
```

Competing hypotheses and falsifiers for independent adversarial review:

* Decoder mismatch: the retained first generation reservation is followed by
  `constrained JSON decoding unsupported by this greedy Transformers gateway`;
  the executed gateway explicitly rejects upstream `response_format` schema
  requests. No model generated malformed JSON: generation inference was zero.
  Exact assembled request/schema was not captured, so full schema compatibility
  is unproven. Offline challenge: recover the schema from pinned upstream source
  and test its complete constraints against a proposed decoder without weights.
  A decoder accepting only JSON syntax does not establish schema parity.
* Reservation exhaustion independently persists if decoding is fixed. Document
  0 counts 3756 prompt +512 reserved output =4268; document 1 counts 3757+512
  =4269, cumulative 8537 (345 over 8192); document 2 also 4269, hypothetical
  total 12806 (4614 over). All prompt counts are measured tokenizer counts of
  refused requests, not model consumption. Prior estimates of assembled prompts
  were not retained; estimate error cannot honestly be calculated. The small
  source text/chunk limit is not an assembled-prompt token estimate.
* Startup embedding used/reserved 3 input tokens. Actual generation input/output
  was 0/0. After first refusal charged cumulative reservation remains calls=2,
  input=3759, output=512; headroom is 30 calls/4433 input/1536 output and 3924
  ingestion combined tokens. Documents 1/2 were denied without extra reservation.
  These are arithmetic headrooms, not permission for further execution. Offline
  falsifier: replay recorded counts through Budget (covered by test_budget).

Minimal proposals only: add a schema decoder with complete pinned-schema support
using unchanged float32 weights/tokenizer/greedy settings; separately investigate
upstream-supported batching or removing redundant prompt material only if equal
facts, occurrence identity and full extraction semantics can be proven offline.
Do not drop documents, strip schema, refund failed reservations, change caps or
switch models to obtain success. If full semantics cannot fit the existing budget,
record setup/protocol incompatibility. Independent current-head validator and
fresh adversarial diagnosis plus explicit owner authorization are required before
any runtime resumption. No recall, ranking, p95 or performance conclusion exists.
