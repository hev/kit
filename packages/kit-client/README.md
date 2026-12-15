# @hevmind/kit-client

Use Node 20+ or Bun, with a matching `hev` executable and dispatch configured.
From a checkout run `npm install ./packages/kit-client` or
`bun add ./packages/kit-client`. The ESM package includes TypeScript
declarations and has no runtime dependencies.

```ts
import { createClient } from "@hevmind/kit-client"

const kit = createClient({ timeoutMs: 30_000 })
const peers = await kit.peers.list()
const hosts = await kit.dispatch.list()
const threads = await kit.board.list("memos")
const hits = await kit.traces.search("deploy", { since: "7d", limit: 5 })
console.log(peers.length, Object.keys(hosts).length, threads.length, hits.length)
```

Set binary to an executable path, workspace and host to dispatch selectors
and timeoutMs to a positive integer (default 30000 per request).
Set baseURL and token together for HTTP peer list and send. Provide from
as your authorized host/name to send. Register hevd separately with
`await kit.peers.setHost(name, endpoint, token)` via stdin.

Catch KitError and check code for INVALID, TRANSPORT or TIMEOUT.
Errors omit credentials, payloads and raw diagnostics. Treat successful
responses as private. Kit owns Layer storage and hybrid search or uses
Starter Kit files locally. See the [SDK guide](../../docs/sdk.md).
