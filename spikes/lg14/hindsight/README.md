# Pinned Hindsight preparation (LG14, exposed synthetic only)

**Execution blocked; no Hindsight retrieval or performance result exists here.**
This is isolated preparation, not a matched evaluation or Kit integration.
`blocked-run.json` is a real preflight outcome, not a simulated competitor run.
The HTTP smoke path calls actual upstream retain/recall if a dedicated local
server is supplied. Unit tests inject responses to test plumbing only.

## Authority, revision and dependencies

Authoritative project: https://github.com/hindsightai/hindsight (the paper's
https://github.com/vectorize-io/hindsight redirects there). Pinned source:
`0f6f5c64c610a8e04bb2248c53fc28e038eb5f15`, version 1.3.2, MIT copyright
Vectorize AI, Inc. `upstream.lock.json` freezes source and dependency-lock hashes,
license hash and the inspected HTTP API. Transitive Python dependencies and
wheel/source hashes live in that revision's **uv.lock**, not floating pip ranges.
No upstream code or model is vendored. Retain the upstream LICENSE on checkout.
Container tags in upstream examples are floating and are NOT accepted pins.

Reproduction from this repo root (owned sibling checkout only):

```sh
python3 spikes/lg14/hindsight/setup.py ../hindsight-upstream
# Optional, bounded 300s dependency install; no services or model calls:
python3 spikes/lg14/hindsight/setup.py ../hindsight-upstream --install
uv sync --project ../hindsight-upstream --frozen --package hindsight-api --python 3.14.7 --dry-run
python3 -m unittest discover -s spikes/lg14/hindsight -v
python3 spikes/lg14/hindsight/runner.py --checkout ../hindsight-upstream --output /tmp/hindsight-preflight.json
# Last command intentionally exits 2: missing execution gates.
```

Observed environment: Linux x86_64, Python 3.14.7, uv 0.12.9, Docker 29.8.2.
Only clone, source inspection and frozen resolver dry run were performed; the
full package/model install and service startup were NOT performed. No shared
service, model, port or database was changed. No credentials are needed for
local models; no paid API is configured. Do not use subscription providers as
an unaccounted substitute. Any future secret must use `hev secrets` per order.

## Local setup still required before actual smoke

Upstream supports Ollama, LM Studio, an OpenAI-compatible llama.cpp sidecar,
and optional in-process llama.cpp (`local-llm` extra; absent from the published
standard image). Source examples name Gemma 4 E2B Q4_K_M (8192 context) and
Qwen2.5-7B-Instruct Q4_K_M. These are **upstream-supported examples, not verified
models, frozen choices or recommendations for parity**. Embedding and reranker
are separate local models; their weights/tokenizers also need exact revisions.
Upstream CPU example warns retain can exceed its LLM timeout. This host has no
`ollama` executable, no listener on 11434 or 8080, no language/embedding/reranker
model directories in the inspected HuggingFace hub cache, no Hindsight Docker
image, and no `nvidia-smi`. No claim about all host accelerators follows from that.

Missing: frozen inference engine/build and model weight hashes; actual model
tokenizers; embedding/reranker weights and runtime pins; locally provisioned
PostgreSQL with required extensions (or pinned pg0 binary); resource allocation;
complete per-call usage ledger and **hard cumulative token-budget enforcement**.
No credential is the blocker. Python resolver availability is established, not
installed-runtime feasibility. Downloading several GB or claiming CPU latency
without a run would not resolve the missing matched manifest.

Once those dependencies and a pre-run manifest exist, start a **new dedicated
upstream process/database per question**, bind only `127.0.0.1` on a peer-cleared
port, and restrict model traffic to the owned local inference service. Use
`uv run --project ../hindsight-upstream --frozen --no-sync --package hindsight-api hindsight-api --host 127.0.0.1 --port 18888`.
Supply an owned local database URL through `HINDSIGHT_API_DATABASE_URL`; do not
inherit an ambient shared database. Never run the upstream example unchanged:
it auto-downloads models and exposes ports with floating images.

Freeze settings before any smoke: temperature 0 via
`HINDSIGHT_API_LLM_TEMPERATURE=0`, one worker, model context 8192, local inference
seed 0 where supported (record unsupported seeds),
`HINDSIGHT_API_LLM_MAX_CONCURRENT=1`, `HINDSIGHT_API_LLM_MAX_RETRIES=0`,
`HINDSIGHT_API_RETAIN_LLM_MAX_RETRIES=0`. Record all per-operation overrides,
consolidation behavior, prompts, default config and complete service environment;
we do not assert these few settings exhaust upstream defaults. Model providers
must not silently override temperature/context. No reader or judge is run here.

After startup, an explicitly unscored diagnostic can use:

```sh
python3 spikes/lg14/hindsight/runner.py --checkout ../hindsight-upstream \
  --synthetic-smoke --base-url http://127.0.0.1:18888 --output /tmp/hindsight-smoke.json
```

This path is NOT ready for evaluation: it cannot verify the running server's
source/model identity or enforce cumulative upstream call budgets. It always
marks output ineligible and uses only bundled exposed synthetic text. Do not
replace that input with private, fixture gold or sealed cases. It requests
synchronous `/memories` retain and `/memories/recall`, preserving dates and local
occurrence handles. It creates a fresh random bank and deletes it even on error.
Also stop the owned server and remove its owned DB after each question: bank
names alone are insufficient process/database isolation for scored runs.

Teardown: terminate only the foreground process you started (Ctrl-C), then
remove only the explicitly owned per-run database/volume and checkout/venv when
no longer needed. Do not kill by port/name, prune Docker, stop shared models or
remove caches used by peers. No services started in this preparation need teardown.
The ignored sibling source checkout may be retained as reproducibility evidence.

## Protocol and accounting gates

Fixture draft PR #496 head `5dab217bbaaea998da2b12869df405dd0f750006`,
`spikes/lg14/fixtures/PROTOCOL.md` v1; hash in lock. Read-only coordination,
no copying/import of unmerged memory pilot #495. Only after owner merge may a
separate adapter consume the merged pilot with its own pins and compatibility checks.

Adapter accepts exactly question + sessions(date, messages(role/content)).
Caller supplies public cutoff separately. Unknown metadata and future dates fail
instead of filtering or shifting occurrence positions. Internal document handles
are derived zero-based occurrence positions, never dataset source IDs. Identical
sessions retain separate handles. Ranked facts map to sessions by first occurrence
of each handle, maximum ten; unmapped provenance fails. Scorer alone receives gold;
score prefixes @5/@10 with fixture scorer later. This mapping must be verified on
real upstream data, including dedup/consolidation, before eligibility. Upstream
observations without single-document provenance deliberately fail, not guessed.

Required parity: same full allowed facts/dates/cutoff, corpus <=32768 UTF-8 bytes,
actual tokenizer <=8192 input tokens, ingestion <=8192 tokens, query+reader
<=8192, reader <=512 output, ten sessions, retain 60s/query 30s, one attempt.
The smoke currently checks serialized public byte size (a conservative cap),
sets recall response `max_tokens=8192` and socket timeouts; **these do not enforce
total internal ingestion/query model tokens or wall-clock deadlines**. Retain can
make multiple extraction/consolidation calls. A killable per-run process watchdog
and token-budget gateway with pinned tokenizers are required for matched runs.
The recalled fact budget also does not bound full returned-session reader tokens.
No silent truncation or imaginary zero-cost accounting is allowed.

Each smoke result records ingestion/query elapsed seconds (including errors),
null token/CPU/GPU/dollar values with explicit gaps, error and cleanup status,
input/source/config hashes. `p95` uses nearest-rank ceil(.95*n), retaining measured
query failure durations; ingestion failure has no query observation and remains a
failure in the paired denominator. No query was run here: n=0, p95=null, no
cold/warm latency or score claim. The source supports real retain/recall/reflect;
this does not establish comparative quality from published scores.

Before eligibility add signed pre-run manifest with commands, all config/prompt/
model/tokenizer/container hashes, hardware, cold/warm state, total calls/tokens,
CPU/GPU seconds, price snapshot and local cost methodology, raw timings, failures
and timeout counts. Freeze hash before tuning. Unknown accounting stays null,
never zero. Never tune on sealed results.

Dispatcher's halt policy: halt promotion/hill climbing on >=10pp full paired dev
complete@5 deficit to matched Hindsight/hybrid, two rounds without improvement,
leakage/fabricated proof/broken parity/severe control regression. Tiny fixtures
trigger investigation only. Require fresh independent adversarial hev review and
independent validator, blind paired wins/losses and oracle/graph-off/shuffled-edge/
strong-simple controls. Competing hypotheses: source dedup loses occurrences
(falsify with identical-session provenance); extraction drops needed facts
(falsify with oracle evidence); graph adds no retrieval value (falsify against
matched hybrid). Resume only after isolated reproducible cause, distinct predicted
fix and predeclared success/rollback. No experiment/promotion occurred here.
