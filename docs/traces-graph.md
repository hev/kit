# Opt-in trace graphs

`hev traces graph related SESSION --endpoint URL --workspace ANCHOR --graph NAME`
reads bounded, directed paths from an explicitly configured private Layer graph.
There is no default endpoint and no background capture or sync. It does not infer
proof from similar sessions. Each returned link is a caller assertion with cited
provenance; inspect those sources before relying on it. An empty bounded result
means missing proof, not proof that no relationship exists.

```
hev traces graph sync --manifest ./scope.json --endpoint "$PRIVATE_LAYER_URL" \
  --workspace my-workspace --graph my-graph \
  --members traces,runs,evidence --max-records 20
hev traces graph related session-example --endpoint "$PRIVATE_LAYER_URL" \
  --workspace my-workspace --graph my-graph --namespace traces \
  --depth 3 --fanout 16 --work 128 --output 20 --json > paths.json
hev traces show session-example --namespace my-trace-archive
```

Use `HEV_TRACE_GRAPH_KEY` for optional bearer authentication. The endpoint must
be explicitly supplied; credentials never come from the normal cloud config.
HTTP is accepted only for loopback; remote endpoints require HTTPS. Redirects
are refused. The default deadline is 10 seconds for the entire command.

Sync reads a local manifest (at most 128 KiB), never writes the trace archive,
and sends only the listed metadata to the listed member namespaces. Export
only records you are authorized to use. Do not include client records, private
projects, raw transcripts, prompts, tools, secrets or semantic suggestions. Labels
are optional short descriptions you have reviewed for disclosure. No directory
scan, wildcard scope or automatic relationship extraction is performed.

Manifest version 1:

```json
{
  "version": 1,
  "records": [
    {"namespace":"traces","id":"session-example","kind":"session",
     "session_id":"session-example","trace_id":"trace-example","run_id":"run-example",
     "source_namespace":"my-trace-archive","source_revision":"capture-1",
     "label":"Session metadata"},
    {"namespace":"runs","id":"run-example","kind":"run",
     "session_id":"session-example","run_id":"run-example",
     "source_namespace":"my-trace-archive","source_revision":"capture-1"}
  ],
  "links": [
    {"id":"session-run-v1","from":{"namespace":"traces","id":"session-example"},
     "to":{"namespace":"runs","id":"run-example"},"kind":"launched_as",
     "provenance":[{"namespace":"traces","id":"session-example"}]}
  ],
  "delete_links": [],
  "delete_records": []
}
```

Each record requires an original `session_id` and `source_namespace`; records
of kind `session` must keep that session ID as their document ID. `trace_id` and
`run_id` preserve original provenance when available. Optional `board_id`
records an explicitly selected board post; it produces a `hev board show ID`
citation in addition to `hev traces show SESSION --namespace SOURCE`. No board
posts are discovered implicitly. Unknown fields are rejected. Source revisions
are optional immutable capture/version identifiers, not inferred timestamps.

The default cap is 20 records, 20 links and 20 deletions (each category); an
explicit `--max-records` may raise it to 100. All references must belong to
`--members`; all records and references are validated before the first request.
Sync first creates/replays the immutable graph membership, applies explicit
link and document deletions, upserts metadata, resolves fresh revisions, then
writes explicit links. Source writes use Layer's supported namespace write
route. Replaying identical records and links is idempotent. Omission never
deletes a record. Updates invalidate old references; Layer prunes stale or
deleted endpoints and provenance. A tombstoned link ID cannot be reused: choose
a new ID for a replacement. Partial failures are reported; replay the manifest
after resolving the cause. Sync is not a cross-store transaction.

The default display shows concise paths with reviewed labels, short IDs and
revision hints. `--detail` includes full provenance and Kit inspection commands.
`--json` exports the actual Layer paths, including vertices, link IDs, kinds,
revisioned provenance and metadata labels/citations for their documents. It
makes no completeness or semantic proof claim. `--timeout` bounds the whole
request sequence; `--depth`, `--fanout`, `--work` and `--output` bound traversal.

Requires a Layer gateway supporting named document graphs: namespace writes,
revisioned reference resolution, immutable explicit links, deletion and bounded
`expand` over `seed_ids`. Graph storage and authorization are configured by the
gateway operator.

## Transcript links and local refresh

`related ... --dashboard-origin https://dashboard.example.org` adds labeled
transcript URLs to the display and JSON `source_links`. This is an explicit trust
decision: use only an origin authorized to serve the selected trace namespace.
The URL is `/?session=<encoded original session_id>&view=dashboard#transcript`.
Dispatch `trace_id` is never a transcript ID. Without this flag, citations keep
their Kit inspection argv and no dashboard URL is produced. Origins must be
HTTP(S) origins without credentials, paths, queries or fragments; HTTP is
accepted only on loopback. Neither origin is contacted to generate links.
Optional `--board-origin https://board.example.org` produces a separate
`/t/ID` board thread URL. A board's transcript is labeled **Citing session**;
it does not claim the session authored the post. No origins come from cloud
configuration, graph attributes or the manifest.

Refresh is a separate local operation that prints a reviewed manifest to stdout:

```
hev traces graph refresh --manifest scope.json --sources sources.json \
  --members traces,orders,evidence,runs --max-records 100 > refreshed.json
```

It makes no gateway requests, changes no input files and performs no sync.
The explicit source map is version 1:

```json
{"version":1,"sources":[
  {"namespace":"orders","id":"order-example","history_file":"./history.json",
   "result_file":"./latest/result.json"},
  {"namespace":"evidence","id":"validation-example","result_file":"./validator/result.json"}
]}
```

Paths are relative to the source map file. Only listed existing records are
refreshed; others, including board citing sessions, are preserved. Each file
must be a regular JSON file of at most 128 KiB. At most 100 source entries and
100 attempts per order are accepted. There is no directory scan. Kit history
and result files may contain other fields; only session ID, trace ID, revision
and attempt number are projected, never raw logs, order text or tools.
All source JSON (the mapping, history and result files) rejects duplicate keys,
including Unicode simple-fold equivalents matched by `encoding/json` (such as
long s/s and Kelvin sign/k), at every nesting level before projecting metadata.
Literal and JSON-escaped keys follow the same rule; distinct keys such as dotted
capital I/i remain distinct. Ignored fields may contain any valid JSON number
(including `1e400`); numbers decoded into typed metadata must fit that field.
Nesting is limited to 32 levels. Unknown unique history/result fields remain
accepted; ambiguous JSON fails the entire refresh without emitting a manifest.

For an order, `history_file` supplies numbered `attempts[].result`; optional
`result_file` supplies the final attempt's current result. Attempt numbers must
start at 1 without gaps; every attempt needs an actual `session_id`. The first
attempt remains the order's session, and `attempts` metadata retains each run's
session, trace ID and source revision for labeled inspection links. Refresh
rejects removal or replacement of existing attempt sessions, replacement of the
order's first session, or replacement of a run's original session.
For each existing order attempt, omitted `trace_id` and `head_sha` preserve the
manifest's `trace_id` and `source_revision`. Different nonempty values are
rejected, including for the final attempt supplied via `result_file`. The same
checks merge history with that final result before comparing with the manifest;
an omitted field in the final result cannot erase history provenance. Previously
empty fields may be filled, and new attempts may be appended. A running attempt
can acquire its first head on completion; a nonempty head is never replaced.
Conflicts fail the whole refresh without emitting a manifest.
An omitted optional run `trace_id` preserves the existing ID; replacing an
existing run trace ID is rejected. Evidence follows the same trace-ID rule when
the validator session is unchanged. When evidence selects a different validator
session, its trace ID comes only from that result; an absent ID stays absent
rather than inheriting the previous session's trace.
For a run or evidence record, `result_file` is required and its `head_sha` must
exactly match the record's nonempty `source_revision`. Evidence takes its session
from that validator result, rather than guessing from an implementer or trace
ID. Supply the validator's result file for the cited revision; a wrong revision
fails the whole refresh without emitting a manifest. This is source selection,
not independent verification of the validator's claim. Review the output before
explicitly syncing it; changed metadata invalidates old graph links as above.
Refresh neither discovers relationships nor promotes suggestions to proof.

## Read-only citation overlay

To navigate to a revision-matched reviewer without changing the graph, first
prepare a **records-only** scope (no links or deletions) containing only the
records you intend to refresh. Run the local refresh above against explicitly
chosen validator results, then opt in when reading:

```
hev traces graph related session-example --endpoint "$PRIVATE_LAYER_URL" \
  --workspace my-workspace --graph my-graph --namespace traces \
  --citation-overlay refreshed.json --overlay-members evidence,orders,runs \
  --overlay-max-records 20 --dashboard-origin https://dashboard.example.org
```

The overlay is a version-1 manifest limited to 128 KiB and 20 records by default
(explicit maximum 100). Every entry must select a distinct returned document by
its original namespace and ID and exactly match its nonempty `source_revision`.
Unknown or duplicate fields, links, deletions, absent documents, unscoped identities, changed
kind/source namespace/run/board identity and replaced order/run sessions fail
the whole command without output. Refresh a narrower scope if traversal does
not return every selected document. Origins still require explicit trusted flags.

Only `source_links` and a labeled `navigation_notice` are overlaid. Actual Layer
paths, graph revisions, link IDs, provenance, document metadata and original
`citations` remain unchanged. Evidence adds a **Reviewer citation (revision
matched; navigation only)** from the selected local result and retains the
**Historical source fallback (possibly implementation; not reviewer proof)**.
Without a matching overlay, reviewer proof is labeled unavailable. An invalid
revision is an error, not permission to relabel the historical source as review.
Orders keep the first session and every existing attempt identity; run sessions
cannot change. Board thread and citing-session links remain separate. Navigation
does not independently verify a result or turn a suggestion into proof.
