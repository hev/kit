import { createClient, KitError, type Client, type Hit, type Thread } from "@hevmind/kit-client"

const kit: Client = createClient({ binary: "hev", host: "lab", timeoutMs: 5000 })
const [peer] = await kit.peers.list()
const run = await kit.dispatch.submit({ name: "check-42", repo: "demo", body: "Check the build.\n\n## Acceptance\nReport the build result." })
const thread: Thread = await kit.board.post("memos", "Build check", run.name)
await kit.peers.send(peer.address, thread.title)
const hits: Hit[] = await kit.traces.search("build", { order: run.name, since: "7d", limit: 5 })
await kit.traces.show(hits[0].session_id ?? hits[0].id!)
// @ts-expect-error thread ids are numeric
await kit.board.read("1")
// @ts-expect-error orders require a repository
await kit.dispatch.submit({ name: "run", body: "hello" })
const err = new KitError("TIMEOUT")
