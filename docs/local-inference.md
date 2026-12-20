# Offline inference with hev kit

Point `hev kit` at a local OpenAI-compatible server. No `hev login` or
`HEV_API_KEY` is needed:

```sh
HEV_FOH_LOCAL_BASE_URL=http://127.0.0.1:8000/v1 hev kit
```

Or add this to `~/.hev/config.toml` (or `HEV_CONFIG`):

```toml
[foh.local]
base_url = "http://127.0.0.1:8000/v1"
# Optional fallback if GET /models is unavailable:
models = ["nvidia/Nemotron-Labs-Cascade-3-30B-A3B"]
# Optional per-request timeout; 0 uses the default five minutes:
timeout_seconds = 300
```

The first discovered model is selected when local is the only configured
provider. Select another with `--model local/<id>` or the interactive model
picker. Organization/model IDs retain their slash, for example
`--model local/nvidia/Nemotron-Labs-Cascade-3-30B-A3B`. The `local/` selector
prefix is removed from requests to the server.

`HEV_FOH_LOCAL_BASE_URL` overrides the configured URL. `enabled = true` enables
the default `http://127.0.0.1:8000/v1` URL when none is supplied;
`enabled = false` disables local inference even when a URL is set. Model
discovery has a five-second deadline and uses the configured fallback models
if discovery fails. An explicit `--model local/<id>` skips startup discovery.

Local requests omit Authorization by default. If the server requires a key,
set `HEV_FOH_LOCAL_API_KEY` or `[foh.local].api_key_ref`; the environment variable
wins. Keys are redacted from output and traces and excluded from tool subprocess
environments. HTTP is allowed for loopback, private IPs, Tailscale IPs, and
`.local` hosts; use HTTPS for other hosts. Third-party cloud inference domains
are refused. A LAN server can be used on machines that cannot host a model.

Hosted gateway credentials can coexist with local settings. Gateway aliases
such as `hev-core` continue to use the hosted gateway; `local/...` selects the
local server. Gateway web search and image generation remain hosted features.

On an interactive first start without provider configuration, `hev kit` spends
at most a 40 ms probe budget looking for a loopback OpenAI-compatible server on
ports 8000, 11434, and 8080, or suitable hardware (Apple Silicon with at least
24 GB unified memory, or Linux NVIDIA with at least 20 GB VRAM). It offers to
save local settings and connect, or gives server setup instructions when only
hardware is found. The probe may be inconclusive on a busy machine; explicit
local configuration always works. Declining saves
`~/.hev/foh/offline-offer-dismissed`; remove that file to see the offer again.
`--once` and redirected input/output never prompt or run the probe.
