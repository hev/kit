import { spawn } from "node:child_process"
import { mkdtemp, rm, writeFile } from "node:fs/promises"
import { tmpdir } from "node:os"
import { join } from "node:path"

export class KitError extends Error {
  constructor(code) {
    super({ INVALID: "Invalid Kit input", TIMEOUT: "Kit request timed out", TRANSPORT: "Kit request failed" }[code])
    this.name = "KitError"
    this.code = code
  }
}

export function validate(ok) {
  if (!ok) throw new KitError("INVALID")
}

export function endpoint(raw, secure) {
  try {
    const url = new URL(raw)
    return !url.username && !url.password && !/[?#]/.test(raw) &&
      (url.protocol === "https:" || (url.protocol === "http:" &&
        (!secure || ["localhost", "127.0.0.1", "[::1]"].includes(url.hostname))))
  } catch {
    return false
  }
}

export async function withOrder(document, submit) {
  let dir
  try {
    dir = await mkdtemp(join(tmpdir(), "kit-order-"))
    const file = join(dir, "order.md")
    await writeFile(file, document, { mode: 0o600, flag: "wx" })
    return await submit(file)
  } catch (err) {
    if (err instanceof KitError) throw err
    throw new KitError("TRANSPORT")
  } finally {
    if (dir) await rm(dir, { recursive: true, force: true }).catch(() => { throw new KitError("TRANSPORT") })
  }
}

// Drop raw diagnostics at the boundary. Even a decoder error can quote secrets.
export function transport({ binary, timeoutMs, baseURL, token }) {
  async function request(run) {
    const signal = AbortSignal.timeout(timeoutMs)
    try {
      return await run(signal)
    } catch {
      throw new KitError(signal.aborted ? "TIMEOUT" : "TRANSPORT")
    }
  }

  function cli(args, stdin = "", json = true) {
    return request(signal => new Promise((resolve, reject) => {
      const child = spawn(binary, args, { stdio: ["pipe", "pipe", "ignore"], windowsHide: true })
      const chunks = []
      const abort = () => {
        child.kill("SIGKILL")
        child.stdout.destroy()
        child.stdin.destroy()
        reject()
      }
      signal.addEventListener("abort", abort, { once: true })
      child.once("error", reject)
      child.stdin.on("error", reject)
      child.stdout.on("error", reject)
      child.stdout.on("data", chunk => chunks.push(chunk))
      child.once("close", code => {
        signal.removeEventListener("abort", abort)
        if (code !== 0) return reject()
        try {
          resolve(json ? JSON.parse(Buffer.concat(chunks).toString()) : undefined)
        } catch {
          reject()
        }
      })
      child.stdin.end(stdin)
    }))
  }

  function http(path, body) {
    return request(async signal => {
      const response = await fetch(baseURL.replace(/\/+$/, "") + path, {
        method: body ? "POST" : "GET",
        headers: { Authorization: "Bearer " + token, "Content-Type": "application/json" },
        body: JSON.stringify(body), redirect: "error", signal
      })
      if (!response.ok || body) {
        await response.body?.cancel()
        if (!response.ok) throw new KitError("TRANSPORT")
        return
      }
      return response.json()
    })
  }
  return { cli, http }
}
