import { endpoint, KitError, transport, validate, withOrder } from "./transport.js"
export { KitError }

const text = s => typeof s === "string" && s.trim() !== "" && !s.includes("\0")
const id = s => text(s) && /^[A-Za-z0-9_][A-Za-z0-9_.:@-]*$/.test(s) && !s.includes("..")
const hostName = s => text(s) && /^[A-Za-z0-9][A-Za-z0-9._@-]{0,127}$/.test(s) && !s.includes("..")
const runName = s => text(s) && /^[a-z0-9][a-z0-9-]*$/.test(s) && !s.startsWith("o-")
const positiveInt = n => Number.isSafeInteger(n) && n > 0
function address(s) {
  if (!text(s)) return false
  const [host, name, extra] = s.split("/")
  return hostName(host) && id(name) && extra === undefined
}

function inventory(item) {
  if (item.error && !["offline", "unreachable", "timeout"].includes(item.error)) item.error = "unavailable"
  return item
}

export function createClient({
  binary = "hev", timeoutMs = 30000, workspace, host, baseURL, token, from
} = {}) {
  validate(text(binary) && positiveInt(timeoutMs) && timeoutMs <= 2147483647)
  if (workspace !== undefined) validate(id(workspace))
  if (host !== undefined) validate(hostName(host))
  if (baseURL !== undefined || token !== undefined) {
    validate(text(baseURL) && endpoint(baseURL, true) && text(token) && !/\s/.test(token))
  }
  const { cli, http } = transport({ binary, timeoutMs, baseURL, token })
  const flags = ["dispatch", "--json"]
  if (workspace) flags.push("--workspace", workspace)
  if (host) flags.push("--host", host)
  const dispatch = (...args) => cli([...flags, ...args])

  return {
    peers: {
      async list() {
        const peers = baseURL ? (await http("/v1/peers"))?.data : (await cli(["peers", "ls", "--json"]))?.panes
        if (peers != null && !Array.isArray(peers)) throw new KitError("TRANSPORT")
        return peers ?? []
      },
      async send(target, message) {
        validate(text(message))
        if (baseURL) {
          validate(address(target) && address(from))
          return http("/v1/peers/" + target.replace("/", ":") + "/messages", { from, message })
        }
        validate(id(target) || address(target))
        return cli(["peers", "send", target, "-"], message, false)
      },
      async setHost(name, url, credential) {
        validate(hostName(name) && text(url) && endpoint(url, false))
        validate(text(credential) && credential.length >= 32 && !/\s/.test(credential))
        return cli(["peers", "hosts", "set", name, "--url", url, "--token-file", "-"], credential, false)
      },
      async listHosts() {
        return (await cli(["peers", "hosts", "ls", "--json"]) ?? []).map(inventory)
      },
      async removeHost(name) {
        validate(hostName(name))
        return cli(["peers", "hosts", "rm", name], "", false)
      }
    },
    dispatch: {
      async submit(order) {
        validate(order && runName(order.name) && id(order.repo) && text(order.body))
        validate(order.body.split("\n").some(line => line.trim() === "## Acceptance"))
        const dest = order.host ?? host
        validate(hostName(dest) && (!host || host === dest))
        const fields = { name: order.name, host: dest, repo: order.repo }
        if (order.harness !== undefined) {
          validate(id(order.harness))
          fields.harness = order.harness
        }
        const header = Object.entries(fields).map(([k, v]) => k + ": " + v).join("\n")
        return withOrder("---\n" + header + "\n---\n" + order.body, file => dispatch(file))
      },
      async list() {
        const hosts = await dispatch("ls", "--all")
        for (const item of Object.values(hosts)) inventory(item)
        return hosts
      },
      async show(name) {
        validate(runName(name))
        return dispatch("show", name)
      },
      async say(name, note) {
        validate(runName(name) && text(note))
        return dispatch("say", name, "--", note)
      },
      async close(name, reason) {
        validate(runName(name) && text(reason))
        return dispatch("close", name, "--reason=" + reason)
      }
    },
    board: {
      boards: () => cli(["board", "boards", "--json"]),
      async list(slug = "") {
        validate(slug === "" || id(slug))
        return cli(["board", "ls", "--json", ...(slug ? ["--board=" + slug] : [])])
      },
      async read(n) {
        validate(positiveInt(n))
        return cli(["board", "read", String(n), "--json"])
      },
      async search(query) {
        validate(text(query))
        return cli(["board", "search", "--json", "--", query])
      },
      async post(slug, title, body) {
        validate(id(slug) && text(title) && text(body))
        return cli(["board", "post", "--json", "--board=" + slug, "--title=" + title, "-f", "-"], body)
      },
      async reply(n, body) {
        validate(positiveInt(n) && text(body))
        return cli(["board", "reply", String(n), "--json", "-f", "-"], body)
      }
    },
    traces: {
      async search(query, filters = {}) {
        validate(text(query))
        const args = ["traces", "search", "--json"]
        for (const key of ["order", "harness", "since", "limit"]) {
          const value = filters[key]
          if (value === undefined) continue
          validate(key === "limit" ? positiveInt(value) : id(value))
          args.push("--" + key + "=" + value)
        }
        return await cli([...args, "--", query]) ?? []
      },
      async show(session) {
        validate(id(session))
        return cli(["traces", "show", "--json", "--", session])
      }
    }
  }
}
