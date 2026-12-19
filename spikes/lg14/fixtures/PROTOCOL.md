# LG14 development protocol v2

Frozen before implementation tuning. This branch prepares evaluation only; no
system has been evaluated and no competitor advantage is established. Changes
to protocol, cases, scorer or configuration require a new version and invalidate
comparisons across versions. Run `python3 spikes/lg14/fixtures/validate.py` from
the repository root; `SHA256SUMS` freezes the development artifacts.

## Data and dependency

The stratified 50 and full 500 LongMemEval_S are EXPOSED DEVELOPMENT DATA,
including all previously inspected answers, retrieval traces and reruns. The 30
LongMemEval_S _abs questions form a separate abstention population; never put
them in an answerable recall denominator. Synthetic cases here are also exposed.
Neither these nor derivatives qualify as sealed evidence.

Observed pilot branch d/kit-memory-pilot-1214 head:
1ee5138e13488fe6b4d7d46d81e8eea01c9a9174 (PR #495 OPEN at inspection, not a merged dependency).
Base of this work: d44c8f5a98bfe7a8200dd5f79b4a567bf4f73ee8.
After owner merge, a SEPARATE adapter must consume merged
spikes/longmemeval/run.py and adapter/main.go, pin their actual merged head and
file hashes, and demonstrate contract compatibility. Do not copy, edit or run
the unmerged pilot. Pilot behavior/configuration is not asserted here.

## Input and output boundary

Each isolated request contains only question and ordered sessions with date and
messages (role/content). No labels, source IDs, case IDs, gold, answer, support
positions, dataset tags, hidden facts, future sessions, or cross-question state
reach an adapter. Session positions are zero-based input occurrence positions;
identical text occurrences remain distinct. Output is an ordered list of distinct
integer positions, maximum 10; invalid, duplicate, out-of-range or boolean
positions fail the request. Never repair a ranking. New process/database namespace
per question, destroyed afterward; ingestion sees only sessions before cutoff.
Dates are preserved, never replaced by gold-derived timestamps. Fixture private
metadata stays solely with scorer. `contract.py` is the executable boundary.

## Frozen comparison conditions

All systems ingest the identical complete allowed corpus and receive the same
question, cutoff, dates, token limits and retrieval budget. No external tools,
web, hidden repository, labels or extra facts. Compare recency (descending date,
input position ascending on ties), Starter, hybrid+rerank, explicit graph,
semantic graph, inferred graph, ranked graph, and REAL pinned Hindsight. A toy
implementation cannot stand in for Hindsight. Graph construction may derive
relations only from available text and must retain provenance; inferred edges
are hypotheses, never proof. Denied evidence text is not evidence of its claim.

Freeze before any run: maximum 10 returned sessions, scored prefixes 5/10;
UTF-8 corpus <=32,768 bytes/request, <=8,192 tokens using each pinned model's
actual tokenizer, ingestion <=8,192 tokens and query+reader <=8,192 tokens,
reader output <=512 tokens; no silent truncation. Exceeding any cap is a failure.
Dates/cutoffs are in cases; no later information allowed. No model calls or paid
spend authorized in this stage. `comparison.lock.json` now freezes generation,
embedding, reranker and their exact tokenizer repository revisions, decoding,
precision, CPU policy, budgets, and real upstream Hindsight revision. Model
metadata pins were resolved through the public Hugging Face model API; weights
were not downloaded or executed. This v2 configuration amendment precedes all
tuning; development cases, expected vectors and scorer are unchanged.

Use the generation pin for every arm's extraction/inference model where needed;
use the embedding pin for every semantic index and the reranker pin for every
reranking stage. Recency uses no model. Starter must expose and match these
settings through the later merged-pilot adapter or be reported incompatible;
never silently substitute pilot defaults. Explicit edges use only text-backed
relations; inferred edges use the pinned generation model. All model calls,
including Hindsight extraction/consolidation, count toward the same aggregate
ingestion/query caps. Token accounting uses each stage's pinned tokenizer,
including prompts and outputs; the generation tokenizer also measures the
common serialized corpus. Embedding/reranker context overflow fails, rather
than truncates or changes chunking. Rank ties use ascending occurrence position.

Hindsight source is pinned to the real upstream checkout verified by preparation
PR #497; its uv.lock digest is recorded. Preparation is not execution evidence.
The small CPU model choice is a resource-bounded exploratory configuration, not
a claim about recommended Hindsight quality. Compatibility with upstream prompts
and local resource feasibility are unverified. Do not substitute larger models
without a new protocol version. Reader and judge are explicitly DISABLED/null:
this comparison is retrieval-only; QA remains unavailable.

Execution still requires locally available matching weights, a hashed runtime
package/container lock, exact adapter/arm implementations and prompts, and a
hardware/zero-spend accounting attestation before tuning. Record those artifacts
in a signed run manifest, or report the arm blocked. No remote inference or
weight download is authorized by this lock. Freeze final manifest hash with
winner lock; configuration changes reopen development. Recency is the only
executable baseline in this branch.

## Scoring and claims

For each answerable paired case, complete supporting-session recall@k is 1 iff
ALL required occurrence positions occur in prefix k, otherwise 0. Report mean
@5 PRIMARY, @10, and full-corpus oracle ceiling (all required supports present).
Also report fractional support recall separately, never call it complete recall.
Cases without proof have no recall score. Both arms use the same case set; any
arm failure stays in denominator with score zero; publish missing/failure counts.
Report paired deltas and bootstrap 95% intervals (10,000 resamples, seed 0) only
once real paired results exist. No significance claim from these tiny fixtures.

Retrieval success is not QA accuracy. QA requires separately pinned reader/judge
and independently checked answers; currently unavailable. Abstention is required
on missing proof, unresolved conflicts and denied evidence; outdated answers
and a different commit's evidence fail. Citation precision is supported cited
occurrences / all cited occurrences (empty citations score zero on answered
cases); support coverage requires every gold occurrence. Path accuracy requires
ordered, cited, gold-supported edges for every hop; missing/extra/unsupported
edges fail exact path match. Single-hop controls must not demand invented hops.
Gold answer and gold paths are development-only; future QA must use independent
judging, not just substring matching. Measure leakage probes (labels, future
facts, other questions), abstention precision/recall, stale-answer rate, exact
commit accuracy, path/citation accuracy, ingestion/query tokens, local CPU/GPU
seconds and dollar cost separately, p95 query latency (nearest rank ceil(.95*n),
including failure timeout durations), ingestion latency and all error counts.
Timeout 60s ingestion/30s query, one attempt, no retry-to-green. A fail then pass
is flaky and must be named and investigated. Publish cold/warm status, n, raw
latencies and failure reasons; no p95 claim from fixture validation runtime.

## Sealed final custody (not created here)

After winner/config lock, dispatcher appoints a final worker with no tuning
artifact access and an independent gold checker who did not author cases or
implement systems. In an access-separated private store, generate fresh unseen
histories/questions from independently authored scenario designs: no development
templates, entity substitutions, paraphrases, seeds or generator reuse. Check
history/entity/question/template disjointness against a development fingerprint
inventory without exposing final text to tuners; independently adjudicate every
support occurrence, answerability, cutoff and proof path. Gold checker records
agreement/disagreements and resolves before execution. Hash and timestamp
ciphertext corpus/gold, generator revision, random seed escrow, access log,
checker attestations and winner manifest; dispatcher holds keys. No sealed cases,
seeds, gold or reversible encodings go in this branch, logs or tuning artifacts.

Final worker gets locked systems and only public input projection; scorer alone
gets gold. Execute all frozen arms once on identical cases, retain failures,
release aggregate results and custody attestation after scoring. An execution
bug requires invalidating the entire final batch and a NEW independently authored
sealed set after a new lock; never use final feedback to tune and rerun.
This document is a custody PLAN, not proof of independence: independent staff,
private store/ACLs, fresh authorship, disjointness checker,
merged pilot, runtime compatibility and resource feasibility remain unresolved gates.
No final cases or gold have been generated or stored by this work.

## Lock and interpretation

Publish overall and per-category counts; pair only identical case inventories.
Do not drop difficult cases or select a winner on QA when only retrieval is
measured. Lock the arm with highest complete recall@5 on exposed development
cases, with fewer failures, then lower query tokens, then lexicographic arm name
as deterministic ties; eligibility requires zero leakage failures and a complete
pinned manifest. This selects an exploratory candidate, not proof of generality.
No arm is eligible yet. The final result must include all locked comparison arms,
not just the selected candidate. Freeze the complete development tree hash and
winner config before the independent final worker sees any final questions.

`expected.json` contains manually specified ranking/score vectors for scorer
validation, not predictions of evaluated systems. `development_response` checks
exact synthetic answers, stale-answer sentinels, citations and paths only; it
cannot replace an independent reader/judge. `paired_recall` retains missing or
invalid outputs as failures and zero scores in the answerable denominator.
The oracle ceiling is full allowed corpus, not a system's returned top ten;
the six-hop case deliberately has complete@5=0 and complete@10=1.
