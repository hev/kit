---
id: "skills-shelf"
title: "Search installed skills"
heading: null
group: null
order: 4
url: "/docs/skills-shelf"
anchor: null
terms: []
hash: "be40d2a94b26008238c9dab25a51c75bf7d471ca1898dd9f8d59ecabe9dd48bd"
mode: "agent-primary"
facts: []
sources: [{"chunkId":"skills-shelf","url":"/docs/skills-shelf","anchor":null}]
---

## Search the shelf

```sh
hev skills search "write the failing test first"
hev skills search --pack pstack --json "verification"
```

Each pin is chunked and indexed with its licence and publisher on every
chunk. Without a hev layer key the index is a local file searched by words;
with one it is a `<namespace>-skills` namespace in your own hev layer account,
searched by meaning and words. `hev skills shelf index` rebuilds it. Only
installed pins answer a search.

Skill capture records the pinned commit on each skill load from the shelf, so
a [trace](/docs/traces) can be joined to the exact skill text a worker read.
