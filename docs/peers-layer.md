# Peer messaging and dispatch notices on Layer

Set the same Layer endpoint and namespace on all participating hosts. Use a
namespace shared only by trusted participants. Access to the namespace grants
read and write access to session metadata, messages and notices. Host and
member filters select queues and do not enforce access control.

```toml
[layer]
endpoint = "https://layer.example.org"
namespace = "team"

[peers]
store = "layer"
# namespace = "custom-peer-journal"
```

The default companion namespace is `team-peers`. The usual HEVLAYER endpoint,
namespace and key environment variables override the Layer settings. An endpoint
with credentials selects Layer automatically. A key or key reference without an endpoint
uses hosted Layer. An endpoint alone needs explicit `store = "layer"`.
Use `store = "file"` for offline operation. Existing
local history stays in its original store. A failed Layer request returns an
error so retries can use the same ID in the same journal.

For `hev dispatch notices pull`, configure the member key assigned on the
origin host. Set `notice_host` when the dispatch alias differs from the
origin's canonical host label. The orchestrator pull uses the same host
mapping and does not require a member key.

```toml
[hosts.build]
notice_host = "mini"
notice_member = "alex"
```

## Journal layout

The namespace uses `id`, `kind`, `host`, `stream`, `created` (Unix milliseconds)
and `payload` (JSON string). Document IDs hash the kind, host, stream and
logical key. Writes use an absent-ID condition. Reads use strong consistency
and ascending ID pages of at most 1,000 rows, following the returned cursor.

| Kind | Stream | Logical key |
| --- | --- | --- |
| peer | Session inbox | Message ID |
| peer | Session receipts | Message ID, incarnation and receipt type |
| peer | Session chats | Chat ID for discovery, chat ID and entry ID for text |
| presence | inventory | latest (one row per host) |
| delivery | Recipient session | Message ID |
| claim, delivery_result | Delivery document ID | Delivery document ID |
| member_notice | Member key | Dispatch event ID |
| orchestrator_notice | Orchestrator name | Notice ID |

The JSON payload is non-filterable. Notice updates compare its filterable
SHA-256 hex digest in `payload_sha` and replace both fields atomically. A retry of the initial event cannot reset an acknowledgement.

hevd publishes inventory every ten seconds. The conditional upsert accepts
absent rows or timestamps at least as new as the stored `created` value.
Readers consider the latest snapshot within 90 seconds. A registered inbox receives messages directly
with its published incarnation. Local inbox commands reconcile receipts at
read time. For an interactive terminal or dispatch run, hevd claims a queued
delivery before performing the local action. This gives at-most-once execution.
A crash between claim and completion can leave an unknown outcome. Check the
recipient before resending with a new ID. Screen reads still use the existing
interactive transport.
