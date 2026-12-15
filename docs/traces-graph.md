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
