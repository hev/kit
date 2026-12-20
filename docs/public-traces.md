# Public trace snapshots

`hev traces publish ID --dry-run --out snapshot.json --author hev` builds a
`public_trace_v1` JSON snapshot locally. Review the file before publishing.
Dry runs make no identity or public API calls. Without a configured author,
a dry run uses `anonymous`; supply `--author` for a representative preview.

`hev traces publish ID --title 'A debugging session'` uploads a gzipped
snapshot and prints its public URL. Use `--json` for machine-readable results.
`--note` adds public prose; `--out` also saves the submitted snapshot locally
with owner-only permissions when creating the file.

`--tree` accepts a session prefix or exact trace ID and selects every session
with that trace ID. Multiple arguments form a bundle, preserving argument
order and de-duplicating overlapping selections. Parents precede children;
agent relationships and dispatch span ancestry resolve links within the
selection. Sessions without recorded parent relationships remain roots.

`hev traces public ls --json` lists publications.
`hev traces unpublish PUBLIC_ID` removes a publication.
All hosted operations use the signed-in `[kit]` key and API origin, with
`HEV_API_KEY` and `HEV_KIT_SERVICE` overrides. Identity comes from `/v1/whoami`
for uploads unless `--author` is supplied. Adam/hev map to `hev`, hevbot
accounts to `hevbot`, and other author names to lowercase slugs.

The builder uses an explicit allowlist: private storage fields and session
UUIDs never become public fields. Public IDs are `s1`, `s2`, etc. Retained
strings undergo secret scrubbing using a fresh ephemeral salt per snapshot,
including re-fingerprinting archived redaction markers. Home paths become
`~`, workdir paths become relative, known host names and private Tailscale
identifiers are scrubbed. Relative paths, code diffs, tool outcomes, usage,
and relationships are retained. The tests exercise each policy in both
directions and verify that source archive values remain unchanged.

Start context is omitted unless `--include-context` is passed; included context
still undergoes scrubbing. Image markers become `[image omitted]` and image
metadata is removed unless `--include-images` is passed. Image capture stores
bytes outside archive rows, so this option includes available scrubbed
metadata rather than fetching remote blobs. Text can describe sensitive
business information beyond recognizable secrets: review the local snapshot.

Uploads, lists, identity reads, and deletes have a 30-second bound, refuse
redirects, and limit responses to 4 MiB. Public IDs cannot contain path
separators. Server error bodies are never echoed with credentials or content.
