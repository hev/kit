import test from "node:test"
import assert from "node:assert/strict"
import { execFileSync } from "node:child_process"
import { existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { createClient, KitError } from "@hevmind/kit-client"

const token = "private-test-credential-00000000000000"
function temp(t) {
  const dir = mkdtempSync(join(tmpdir(), "kit-test-"))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  return dir
}

test("invalid arguments never reach hev", async () => {
  const c = createClient({ binary: "/missing" })
  for (const call of [
    c.peers.send("", "hello"), c.peers.removeHost("../host"),
    c.board.post("", "title", "body"), c.board.post("memos", " ", "body"),
    c.board.reply(0, "body"), c.dispatch.submit({ name: "x" }),
    c.dispatch.submit({ name: "x", host: "lab", repo: "demo", body: "missing criteria" }),
    c.dispatch.submit({ name: "x", repo: "../demo", host: "lab", body: "job" }),
    c.dispatch.say("--help", "note"), c.traces.show("../x"), c.traces.search("q", { limit: -1 })
  ]) await assert.rejects(call, { code: "INVALID" })
  assert.throws(() => createClient({ baseURL: "http://example.org", token }), { code: "INVALID" })
})

test("HTTP peer routes, authorization and redaction", async t => {
  const client = createClient({ baseURL: "https://kit.example/", from: "lab/a", token })
  const calls = []
  t.mock.method(globalThis, "fetch", async (url, options) => {
    calls.push({ url, options })
    if (calls.length === 3) throw new Error("Bearer " + token + " other-secret")
    return Response.json({ data: [{ address: "lab/b" }] })
  })
  const [peer] = await client.peers.list()
  await client.peers.send(peer.address, "hello")
  assert.equal(calls[0].url, "https://kit.example/v1/peers")
  assert.equal(calls[1].url, "https://kit.example/v1/peers/lab:b/messages")
  assert.equal(calls[1].options.headers.Authorization, "Bearer " + token)
  assert.equal(calls[1].options.redirect, "error")
  assert.ok(calls[1].options.signal instanceof AbortSignal)
  assert.deepEqual(JSON.parse(calls[1].options.body), { from: "lab/a", message: "hello" })
  await assert.rejects(client.peers.list(), err => err instanceof KitError &&
    err.code === "TRANSPORT" && !String(err).includes(token) && !String(err).includes("other-secret"))
})

function fake(t, code) {
  const path = join(temp(t), "fake hev")
  writeFileSync(path, "#!/usr/bin/env node\n" + code, { mode: 0o700 })
  return path
}

test("orders use private files, notes stay literal, and tokens use stdin", async t => {
  const binary = fake(t, `
    const fs = require("node:fs")
    const args = process.argv.slice(2)
    const file = args.at(-1)
    if (args[0] === "peers") {
      const secret = fs.readFileSync(0, "utf8")
      if (secret.length !== ${token.length} || args.join(" ").includes(secret) ||
          args.at(-2) !== "--token-file" || file !== "-") process.exit(1)
    } else if (file.endsWith(".md")) {
      console.log(JSON.stringify({file, mode: fs.statSync(file).mode & 511, doc: fs.readFileSync(file, "utf8")}))
    } else console.log(JSON.stringify(args))
  `)
  const c = createClient({ binary, host: "lab", workspace: "demo" })
  const receipt = await c.dispatch.submit({ name: "run", repo: "demo", body: "Check.\n## Acceptance\n--literal" })
  assert.equal(receipt.mode, 0o600)
  assert.match(receipt.doc, /host: lab/)
  assert.ok(receipt.doc.endsWith("## Acceptance\n--literal"))
  assert.ok(!existsSync(receipt.file))
  assert.deepEqual(await c.dispatch.say("run", "--resolve $(literal)"),
    ["dispatch", "--json", "--workspace", "demo", "--host", "lab", "say", "run", "--", "--resolve $(literal)"])
  await c.peers.setHost("lab", "http://localhost:7790", token)
})

test("subprocess deadline and failure redaction", async t => {
  const slow = createClient({ binary: fake(t, "setInterval(() => {},1000)"), timeoutMs: 40 })
  await assert.rejects(slow.peers.list(), { code: "TIMEOUT" })
  const failing = createClient({ binary: fake(t, 'console.error(require("fs").readFileSync(0,"utf8"));process.exit(1)') })
  await assert.rejects(failing.peers.setHost("lab", "http://localhost:7790", token),
    err => err.code === "TRANSPORT" && !String(err).includes(token))
})

test("compiled hev with Starter Kit files and isolated dispatch", async t => {
  const home = temp(t)
  const binary = join(home, "hev")
  execFileSync("go", ["build", "-o", binary, "../../cmd/hev"], { timeout: 180000 })
  const env = process.env
  process.env = { HOME: home, PATH: env.PATH, TMUX_TMPDIR: home }
  t.after(() => { process.env = env })
  const cfg = join(home, ".config", "hev")
  mkdirSync(cfg, { recursive: true })
  writeFileSync(join(cfg, "dispatch.toml"), "cap=1\n[hosts.local]\nlocal=true\n")
  const run = join(home, "dispatch", "check-42")
  mkdirSync(run, { recursive: true })
  writeFileSync(join(run, "meta.json"), JSON.stringify({ name: "check-42", host: "local", repo: "demo" }))
  writeFileSync(join(run, "status.md"), "blocked: test")
  writeFileSync(join(run, "result.json"), '{"outcome":"blocked"}')
  const c = createClient({ binary, host: "local" })
  assert.ok(Array.isArray(await c.peers.list()))
  await c.peers.setHost("lab", "http://localhost:7790", token)
  assert.equal((await c.peers.listHosts())[0].name, "lab")
  await c.peers.removeHost("lab")
  assert.deepEqual(await c.peers.listHosts(), [])
  assert.ok((await c.dispatch.list()).local.reachable)
  assert.equal((await c.dispatch.show("check-42")).files["status.md"], "blocked: test")
  assert.equal((await c.dispatch.close("check-42", "test")).state, "closed")
  assert.ok((await c.board.boards()).some(b => b.slug === "memos"))
  const thread = await c.board.post("memos", "--literal $(title)", "sunflower")
  assert.equal((await c.board.list("memos"))[0].id, thread.id)
  await c.board.reply(thread.id, "reply")
  assert.equal((await c.board.read(thread.id)).posts[1].body, "reply")
  assert.equal((await c.board.search("sunflower"))[0].thread.id, thread.id)
  assert.deepEqual(await c.traces.search("--literal", {
    order: "check-42", harness: "codex", since: "7d", limit: 3
  }), [])
})
