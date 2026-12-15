# Kit client for Go

From your module run `go get github.com/hev/kit/pkg/client@main` and install
the matching `hev` binary. Configure dispatch with a workspace and hosts.
This example uses the current user's Kit settings.

```go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/hev/kit/pkg/client"
)

func main() {
    ctx := context.Background()
    c, err := client.New(client.Options{})
    if err != nil { log.Fatal(err) }
    peers, err := c.Peers.List(ctx)
    if err != nil { log.Fatal(err) }
    hosts, err := c.Dispatch.List(ctx)
    if err != nil { log.Fatal(err) }
    threads, err := c.Board.List(ctx, "memos")
    if err != nil { log.Fatal(err) }
    hits, err := c.Traces.Search(ctx, "deploy", client.Filters{Since:"7d", Limit:5})
    if err != nil { log.Fatal(err) }
    fmt.Println(len(peers), len(hosts), len(threads), len(hits))
}
```

Set Binary to an executable path, Workspace and Host to dispatch selectors
and Timeout to a positive time.Duration (default 30 seconds per call).
Earlier context deadlines win. BaseURL and Token together route peer list
and send to Kit v1 over HTTP. Set From to your authorized host/name to send.
For hevd use `c.Peers.SetHost(ctx, name, endpoint, token)` via stdin.

Use errors.Is with client.ErrInvalid, client.ErrTransport, context.Canceled
and context.DeadlineExceeded. Errors omit raw diagnostics, credentials and
payloads. Successful data including transcripts may be private.
Kit owns Layer storage and hybrid search or uses Starter Kit files locally.
See [the SDK guide](../../docs/sdk.md) for writes and extensions.
