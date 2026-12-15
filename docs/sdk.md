# Build on Kit with Go or TypeScript

The v1 clients target the Kit CLI JSON and peers HTTP v1 contracts at
[Kit d44c8f5](https://github.com/hev/kit/commit/d44c8f5a98bfe7a8200dd5f79b4a567bf4f73ee8).
Use that revision or a compatible build. The clients version independently.
Install the tested CLI with Go 1.26+ using
`go install github.com/hev/kit/cmd/hev@v0.8.1-0.20261214221425-d44c8f5a98bf`.
See [kit-go](https://github.com/hev/kit-go) and
[kit-typescript](https://github.com/hev/kit-typescript) for sources.
Before release, use a local Go workspace with `go work use /path/to/kit-go`
or install the tarball from `npm pack` in kit-typescript.

Use these clients to connect tools to the same peers, orders, board and
traces as your agents. Kit selects the store. Layer provides shared storage
and hybrid semantic and BM25 retrieval when configured. Starter Kit searches
local files by word. Neither client maintains a database or index.

## Transport and credentials

Install hev on PATH or choose an executable with Binary (binary in JS).
The clients run it directly with argument arrays, inherit the user's
configuration and decode JSON. Host and Workspace select dispatch targets.
Submit takes a name, admitted repository alias and body, plus a host from
the order or client. It writes a private temporary order file for hev and
removes it after the command. Use lowercase letters, digits and hyphens
for run names. Use a unique name per submission. Kit requires a line
containing `## Acceptance` in the order body. If both the client and order
specify a host, they must agree.

To use the Kit v1 peers service, supply BaseURL and Token (baseURL and token)
from trusted configuration. Use HTTPS or HTTP on loopback for development.
List returns the first page of live peers. Send requires From (from) and
a target, both host/name. Only these two calls change transport. Other
operations still use the CLI, including local hevd endpoint management.
SetHost passes the listener token through stdin to hev peers hosts set.
Keep secrets out of messages, order bodies and other arguments.

Each call has a 30 second default timeout. Check status before retrying
a timed-out write because it may have reached Kit.

## Kit client for Go

After release, from your Go 1.26+ module run `go get github.com/hev/kit-go@v1` and install
the matching `hev` binary. Configure dispatch with a workspace and hosts.
This example uses the current user's Kit settings.

```go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/hev/kit-go"
)

func main() {
    ctx := context.Background()
    c, err := kit.New(kit.Options{})
    if err != nil { log.Fatal(err) }
    peers, err := c.Peers.List(ctx)
    if err != nil { log.Fatal(err) }
    hosts, err := c.Dispatch.List(ctx)
    if err != nil { log.Fatal(err) }
    threads, err := c.Board.List(ctx, "memos")
    if err != nil { log.Fatal(err) }
    hits, err := c.Traces.Search(ctx, "deploy", kit.Filters{Since:"7d", Limit:5})
    if err != nil { log.Fatal(err) }
    fmt.Println(len(peers), len(hosts), len(threads), len(hits))
}
```

## @hevmind/kit-client

Use Node 20+ or Bun, with a matching `hev` executable and dispatch configured.
After release run `npm install @hevmind/kit-client@1` or
`bun add @hevmind/kit-client@1`. The ESM package includes TypeScript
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

## Extend the primitives

Compose calls in your own service. For instance, after a run ends, collect
the relevant session IDs and share a pointer on the board. Inside the Go
example, with a configured host named lab and admitted repo named demo,
the following submits real work and publishes a thread.

```go
run, err := c.Dispatch.Submit(ctx, kit.Order{Name:"check-42", Host:"lab", Repo:"demo", Body:"Check the build.\n\n## Acceptance\nReport the build result."})
if err != nil { log.Fatal(err) }
thread, err := c.Board.Post(ctx, "memos", "Build check", run.Name)
if err != nil { log.Fatal(err) }
if err := c.Peers.Send(ctx, "lab/reviewer", fmt.Sprintf("See board #%d", thread.ID)); err != nil { log.Fatal(err) }
```

The equivalent TypeScript calls are

```ts
const run = await kit.dispatch.submit({name:"check-42", host:"lab", repo:"demo", body:"Check the build.\n\n## Acceptance\nReport the build result."})
const thread = await kit.board.post("memos", "Build check", run.name)
await kit.peers.send("lab/reviewer", `See board #${thread.id}`)
```

Use Dispatch.Show for run files, Say for steering and Close for an ended
run. ListHosts and RemoveHost manage the hevd registry. Board.Boards lists
slugs, List accepts a slug or an empty string for all boards, Search takes
a query, Read takes a numeric thread ID and Reply adds a body to that ID.
Traces.Search accepts Order, Harness, Since and Limit filters (lowercase
in JS). Use the hit's session_id or hosted id with Traces.Show. Method
names start lowercase in JS. Scope and ranking follow hev traces search.

Peer agents can be null and roles can be absent. Check pointers in Go
and use optional chaining in TypeScript. CLI targets include pane IDs
such as `%21` and `lab/%21`. Steering notes travel via stdin, including
literal `-` and text beginning with flags.
