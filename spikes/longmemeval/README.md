# Opt-in LongMemEval_S retrieval pilot

This spike measures **retrieval, not answer accuracy**, through Kit Starter's
real `trace.Chunks` → `layer.RowOf` → `filearchive.Write` →
`filearchive.SearchPhrasings` path. No production code changes, model, embedding,
paid API, hosted client, daemon, socket or live configuration is used. Synthetic
unit checks run in CI; the dataset benchmark is opt-in and is not scheduled.
Do not publish benchmark scores from this experiment externally.

## Pinned public input

- Original dataset: <https://huggingface.co/datasets/xiaowu0162/longmemeval>
- Revision: `2ec2a557f339b6c0369619b1ed5793734cc87533`
- Exact HF filename: **`longmemeval_s`**, with no suffix.
- Bytes: `278025796`
- SHA-256: `08d8dad4be43ee2049a22ff5674eb86725d0ce5ff434cde2627e5e8e7e117894`
- [Official HF file metadata](https://huggingface.co/api/datasets/xiaowu0162/longmemeval/tree/2ec2a557f339b6c0369619b1ed5793734cc87533?recursive=false&expand=true)
  publishes that value as the LFS object ID. Both download and evaluation verify
  size and hash; an existing file is never silently replaced.
- [Official benchmark format and evaluation](https://github.com/xiaowu0162/LongMemEval):
  this is the original S release, not oracle, M, cleaned, or V2. The upstream
  README now points to the newer cleaned release; do not follow that default.

The file contains 500 questions, including 30 `_abs` questions. Abstention is
identified by that suffix, **not by empty gold**: all 30 original abstention
instances have nonempty `answer_session_ids`. Fifteen histories repeat a source
session ID. We preserve each occurrence with an opaque positional session ID
and map retrieved positions back to original IDs only in the scorer. Three
answerable questions require six distinct evidence sessions, making all-required
hit@5 impossible for those three. They remain in the denominator; @10 is also
reported.

## Reproduce

Use installed Go and Python executables. Version-manager shims may attempt to
bootstrap tools when HOME is temporary; resolve their executable paths first.
Keep the Go module/build caches explicit if needed. The benchmark and tests must
run without TMUX/TMUX_PANE, with a private TMUX_TMPDIR and temporary HOME for
harness/config state. Use an existing empty directory **outside the worktree**
for artifacts. The runner refuses dataset/output paths inside the checkout.

```sh
# From this checkout. Resolve tool executables before changing HOME.
go_bin="$(go env GOROOT)/bin/go"
python_bin="$(python3 -c 'import sys; print(sys.executable)')"
artifact_dir="$(mktemp -d)"
test_home="$(mktemp -d)"
mkdir "$test_home/tmux"
# No dataset is downloaded by tests or CI.
env -u TMUX -u TMUX_PANE HOME="$test_home" TMUX_TMPDIR="$test_home/tmux" \
  "$go_bin" test -count=1 -timeout=180s ./spikes/longmemeval/adapter
env -u TMUX -u TMUX_PANE HOME="$test_home" TMUX_TMPDIR="$test_home/tmux" \
  "$python_bin" spikes/longmemeval/test_pilot.py
"$go_bin" build -o "$artifact_dir/adapter" ./spikes/longmemeval/adapter
"$python_bin" spikes/longmemeval/run.py --fetch "$artifact_dir/longmemeval_s"
"$python_bin" spikes/longmemeval/run.py \
  --dataset "$artifact_dir/longmemeval_s" --adapter "$artifact_dir/adapter" \
  --output "$artifact_dir/pilot50" --count 50
# Optional separate full run. Same policy, distinct outputs, no tuning.
"$python_bin" spikes/longmemeval/run.py \
  --dataset "$artifact_dir/longmemeval_s" --adapter "$artifact_dir/adapter" \
  --output "$artifact_dir/full500" --count 500
```

The Python supervisor sends the adapter only the current question and a history
allowlist of session date, message role and content. It removes source IDs,
`has_answer`, answers, evidence IDs, categories, question ID/date and any extra
fields. A strict Go decoder rejects extra fields even inside messages. Future
questions and other questions' histories never enter an adapter process. Each
question gets a new process, allowlisted environment, temporary HOME and temporary
store; the store is removed on normal exit. The Go adapter opens `filearchive`
directly, so inherited credentials cannot select a hosted backend. It does not
load operator config or call the CLI's live target resolver. A killed adapter can
leave files only inside its owned HOME, which the supervisor removes.

The engine is forced to `HEV_GREP=go` to pin behavior and avoid child processes
for `rg`. Both are Starter's real lexical engines; this is not BM25, semantic
search, the signed-in one-passage-per-session search, or a claim that the plain
Starter CLI performs this question-to-keywords transformation automatically.
`trace.Chunks` uses its default 1200-rune ceiling and 150-rune overlap. Replay
preserves user/assistant roles and session dates in RFC3339 UTC; all turns in a
session use that session's timestamp, since the dataset has no per-turn times.
The adapter does not run native harness capture or the daemon's full ingestion
pipeline. This measures the public-history adapter plus actual Starter chunking,
storage and retrieval, not capture coverage or private work-memory performance.

## Frozen query and scoring policy

`policy.json` is the versioned policy, copied into the manifest before scoring.
`question-terms-or-v1` takes the first eight `internal/grep.Terms` from the current
question and submits each as a singleton OR phrasing. There is one search call,
no retry, expansion, reader, model, history-based query selection or gold-based
query tuning. `SearchPhrasings` applies its normal normalization and ranks chunks
by matched distinct terms, newest date, then chunk ID. We request up to all
indexed chunks, then retain the first ten distinct history occurrences in that
rank order. Metrics use prefixes of five and ten. Fetching all chunks avoids
repeated passages in one session hiding other candidate sessions. There is no
additional scoring or reranking in the adapter.

Sampling reserves one place per `(question_type, _abs suffix)` stratum,
distributes the remaining 40 places proportionally to remaining capacity with
largest fractional remainders (lexical stratum tie break), and picks each
stratum's lowest SHA-256 of `kit-longmemeval-v1:question_id`. Order does not depend
on input order, answers or evidence. The 500 run is separate, not a replacement
for the stratified 50 pilot.

Recency sorts all history occurrences by parsed session date descending, ties
by original history index descending, and selects ten. Scoring maps the first
five/ten retrieved positions to source session IDs and intersects with the set
of gold source IDs. Duplicate source IDs cannot inflate evidence recall.

For answerable nonempty-gold questions report:

- Macro evidence recall: mean per-question `found / required`.
- Micro evidence recall: total found evidence sessions / total required evidence
  sessions, counting a source session once within a question.
- All-required hit@5 and @10 (upstream `recall_all`): fraction of questions with
  every required session retrieved, not merely any one evidence session.
- Numerators, denominators, category breakdown, empty-hit counts, and the number
  of questions whose evidence cannot fit in five.

Abstention has a separate count and empty-hit diagnostic; it never contributes
to retrieval success even when original gold is nonempty. Non-abstention empty
gold also never counts as success and is reported as an anomaly. No reader is
run, so no answer accuracy or abstention correctness can be inferred, including
from returning no hits. Chronological source IDs, dates and user/assistant roles
are never replaced with evidence hints.

`manifest.json` records dataset/revision/hash, Git base revision, exact source and
adapter hashes, policy, selected IDs/strata and time caps. `results.jsonl` records
per-question positions, phrasings, scores, chunk counts and timings, without
history text or expected answer text. `summary.json` records aggregate/category
metrics and replay/search median, p95 and sums. Wall time excludes initial file
hashing/JSON load and build/download; replay covers chunking plus writes, search
covers retrieval plus session reduction. Recency sorting time is also recorded.
The checked-in implementation has no observed-score table. Keep all downloaded
data, binaries, manifests and raw outputs untracked in the dispatch artifacts.

## Proposed nightly pipeline (disabled)

This is a plan, not a cron registration or CI benchmark schedule. An owner must
explicitly enable it later. Use a single host-local job on an isolated runner,
with no secrets, live sockets, production store paths, mounted harness homes,
Layer/Turbopuffer credentials, or network access during replay. A preparation
step can fetch only the pinned public HF object, then verify its size and hash.
Pin the Kit commit, Go/Python versions, policy, dataset and the pilot manifest's
question IDs; allow dataset/policy changes only through review. Run synthetic
safety checks first, then the full 500-question lane nightly. Reserve the frozen
50-question pilot for manual smoke checks, with a separate manifest and
denominator. Keep the nightly lane disabled until the owner approves the runner
and private result destination.

Resource envelope for an initial implementation:

- One job at a time using a runner lock; skip overlapping starts and report them.
- Retrieval-only cost cap: **$0** paid/model spend. No reader or judge in this lane.
- Download once into a checksum-addressed cache: 278 MB, 600-second overall cap,
  30-second socket timeout, strict byte limit, unique owned partial files and
  atomic no-clobber install. Keep at most two dataset versions (600 MB budget).
- Bound preparation/build to 5 minutes, each question to 60 seconds, benchmark
  to 30 minutes and the outer job to 40 minutes. The supervisor enforces question
  and replay limits; an outer runner must enforce build and total job limits.
- Initial runner budget: 2 CPU, 2 GiB RAM, 2 GiB working disk; serialize questions.
  These are proposed limits, not a measured peak-resource claim. Stop on OOM,
  timeout, disk limit or invalid output. Kill only the owned subprocess/process
  group, never a process-name pattern or tmux server.
- Keep the owned job directory until results are validated; remove only that
  directory after receipt. Set umask 077. Never write a test spec to live config.

Failure gates, all fail-closed before considering a score:

1. Reject checksum/size drift, a non-500/duplicate-ID dataset, policy/source hash
   drift, unreviewed sampling changes, malformed dates/roles or unknown adapter
   fields. Pin expected strata counts and selected IDs in the baseline manifest.
2. Fail any safety test, label-invariance test, store-isolation test, malformed
   adapter result, timeout, nonzero process exit, missing question or partial
   output. Do not automatically retry failures. If investigated and repeated,
   retain both attempts and name any test that passes after failing as flaky.
3. Require 50 total questions, the frozen answerable/abstention split, expected
   gold-evidence denominators, zero answerable-empty-gold anomalies, and matching
   independent recency results. In the full lane require 470 answerable, 30
   abstention and three six-evidence questions.
4. Compare to a privately approved same-policy baseline. Initially fail any
   decrease in macro recall or all-required counts at either cutoff, any new
   empty-hit case, or any category decrease. Baseline updates require review;
   never tune on failed nightly cases and silently refresh the baseline. Report
   the ceiling cases separately without removing them from the denominator.
5. Timing is diagnostic until a few stable runs characterize noise; then flag
   search p95 above twice the retained baseline or a lane exceeding its wall cap.
   Timing regressions never justify silently rerunning a retrieval/test failure.

Retention: keep immutable manifests, aggregate JSON, code/binary hashes and
failure logs privately for 90 days; raw per-question outputs for 14 days, failed
attempts for 30 days, temporary stores only for the current job. Bound aggregate
storage to 1 GiB with oldest-owned-run pruning; never delete another dispatch's
artifacts. Cache the pinned public dataset separately. Store access-controlled
artifact links and a short receipt in the internal workspace only. No public
score posts, automatic PR score comments, external dashboards or emails.

After retrieval is stable, propose a **separate controlled reader study**: freeze
retrieved sessions first; compare the same fixed reader on Starter vs recency,
plus oracle and full-history controls with equal token budgets. Use public text
only. Randomize/blind condition labels, preserve timestamps/roles, and record
truncation. The reader may see the question and retrieved history but no gold,
`has_answer` or evidence labels. Pin prompt, model version, seed, temperature,
max tokens, per-question timeout and an explicitly approved spend cap (default
remains $0/off). A local reader avoids paid cost, but must still have a measured
resource cap. Score answer correctness and correct abstention separately from
retrieval; report multi-evidence coverage alongside them, not as a substitute.

A later judge comparison must pin independent judge versions/prompts, blind the
retriever condition, give gold only to the scorer/judge after generation, sample
human adjudication of disagreements and report uncertainty/agreement. Treat
retrieved text as untrusted data, with no tools or network available to reader
or judge. Do not run a paid judge, schedule either lane, or change live capture
settings under this pilot's authorization.
