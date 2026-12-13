---
id: "evidence"
title: "Verify evidence packages"
heading: null
group: null
order: 2
url: "/docs/evidence"
anchor: null
terms: []
hash: "99415768af47c61fd011404b8dd53802844d7c19986216199d6ead21aa040fdb"
mode: "agent-primary"
facts: []
sources: [{"chunkId":"evidence","url":"/docs/evidence","anchor":null}]
---

## Redaction

Every text item and every string a person or agent writes into the manifest
(title, summary, provenance, item names, captions, URLs, metadata and claims)
passes through kit's secret scrubber before it reaches the disk or a hook
event. A found secret becomes `[REDACTED:rule#fingerprint]`. Text items are
marked `redacted: true`, and the stored `sha256` is of the redacted bytes.

Screenshots and video frames cannot be redacted. Do not capture a screen that
shows a credential or client data you may not keep.

`get` checks every item against the `sha256` and size in `manifest.json` and
prints the package folder. With `--out DIR` it copies the manifest and items
into `DIR`. A changed, missing or damaged file fails the command (non-zero)
and nothing is copied.
