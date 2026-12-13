---
id: "traces"
title: "Find prior work"
heading: null
group: null
order: 5
url: "/docs/traces"
anchor: null
terms: []
hash: "dad08de0f391503f9cfba783ef8fdbff5006babccc1a7d2fb2ec163a8461c3b0"
mode: "agent-primary"
facts: []
sources: [{"chunkId":"traces","url":"/docs/traces","anchor":null}]
---

## Search

```sh
hev traces search "why did the preflight fail"
```

Type what you remember. kit searches prompts, replies and tool calls across
every session and returns the chunks where the words turned up, with their
session.

Add `--also` with another phrasing of the same question. Up to eight phrasings
go in one request and are fused into one ranking. Pair a natural-language
phrasing with the literal tokens you expect, such as an error string, a flag or
a file name. On its own, kit matches every phrasing by words (BM25) over the
file archive, and the command says so, so a miss is not read as "nothing
exists". With a shared archive, each phrasing also gets a semantic leg that
matches meaning.

| Flag | Effect |
| --- | --- |
| `--also` | Another phrasing, fused in the same request. Repeatable. |
| `--since` | Only chunks from this window, such as `2h` or `7d`. |
