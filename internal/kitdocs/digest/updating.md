---
id: "updating"
title: "Check for updates"
heading: null
group: null
order: 6
url: "/docs/updating"
anchor: null
terms: []
hash: "e3d5b6d3052f5d9fb0c909a1ef27f8a8dd41ae652499dcb51064cd13d3b61c49"
mode: "agent-primary"
facts: []
sources: [{"chunkId":"updating","url":"/docs/updating","anchor":null}]
---

## `hev update`

| Command | What it does |
| --- | --- |
| `hev update` | Move to the newest build on this host's channel. |
| `hev update --channel edge` | Record `edge` as this host's channel and move to the newest edge build. `--channel release` records `release`; the host moves once a release is newer than what it runs, or now with `--to`. |
| `hev update --to VERSION` | Move to a named build: `X.Y.Z` or `X.Y.Z-edge.<sha>`. This may move backwards; the channel alone never does. |
| `hev update --check` | Report the newest build on the channel and whether this host is behind. Changes nothing. |
