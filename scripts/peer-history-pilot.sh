#!/usr/bin/env bash
# Companion launcher for Kit Cloud TestPeerHistoryCLI, synthetic fixtures only.
set -euo pipefail
umask 077
unset TMUX TMUX_PANE PEERS_FROM
[[ "$PILOT_API" =~ ^https://127[.]0[.]0[.]1:[0-9]+$ && "$PILOT_DIR" == "$HOME" && ! -e "$HOME/.hev" ]]
TMUX_TMPDIR=$(mktemp -d /tmp/kit-history.XXXXXXXX)
export TMUX_TMPDIR
export PEERS_SELF=fixture
mkdir "$HOME/.hev" "$HOME/workspace"
printf '[kit]\napi = "%s"\nkey = "%s"\nteam_id = "%s"\n' "$PILOT_API" "$PILOT_KEY" "$PILOT_TEAM" > "$HOME/.hev/config.toml"
cat > "$HOME/check" <<'CHECK'
set -euo pipefail
trap 'echo "$?" > "$HOME/status"' EXIT
peers() { timeout 15 "$PILOT_HEV" peers "$@"; }
peers inbox on
epoch=$(peers inbox owner | python3 -c 'import json,sys; print(json.load(sys.stdin)["recipient_incarnation"])')
printf '{"host":"fixture","session":"receiver","epoch":"%s"}' "$epoch" > "$HOME/binding.tmp"
mv "$HOME/binding.tmp" "$HOME/binding.json"
export HEV_PEER_HISTORY_SCOPE="hev/fixture:receiver/$epoch/$PILOT_TEAM"
export HEV_PEER_HISTORY_TOKEN="$PILOT_TOKEN" HEV_PEER_HISTORY_SINCE_MS="$PILOT_SINCE_MS" HEV_PEER_HISTORY_RETENTION_DAYS=1
timeout 10 bash -c 'until [[ -f "$HOME/ready" ]]; do sleep .1; done'
printf 'cobalt /private/fixture whsec_0123456789abcdef0123456789abcdef %s' "$PILOT_KEY" | peers inbox hold --sender synthetic -
id=$(peers inbox --pending --json | python3 -c 'import json,sys;print(json.load(sys.stdin)["messages"][0]["id"])')
peers history-sync --dry-run | grep -q '"eligible":0'
peers inbox ack "$id"
for override in PEERS_FROM=receiver TMUX_PANE=%99999 PEERS_INBOX_TOKEN=expired HEV_WORKSPACE=client HEV_PEER_HISTORY_TOKEN= HEV_PEER_HISTORY_SCOPE=wrong; do
    if timeout 15 env "$override" "$PILOT_HEV" peers history-sync --dry-run; then exit 1; fi
done
peers history-sync --dry-run | grep -q '"eligible":1'
for i in 1 2; do peers history-sync --upload | grep -q '"accepted":1'; done
before=$(sha256sum "$HOME"/.hev/peers/inbox/*)
printf cobalt | peers search --json | python3 -c '
import json,os,sys
r=json.load(sys.stdin)
m,=r["untrusted_history"]
assert m["id"]==sys.argv[1] and "Untrusted" in r["warning"]
assert "whsec_" not in m["message"] and "#" not in m["message"]
assert "cobalt" in m["message"] and "/private/" not in m["message"] and os.environ["PILOT_KEY"] not in m["message"]
' "$id"
[[ "$before" == "$(sha256sum "$HOME"/.hev/peers/inbox/*)" ]]
CHECK
timeout 5 tmux -f /dev/null new-session -d -s receiver -c "$HOME/workspace" 'timeout 75 bash "$HOME/check"'
trap 'timeout 3 tmux kill-session -t "=receiver" 2>/dev/null || true; rm -rf "$TMUX_TMPDIR"' EXIT
timeout 80 bash -c 'until [[ -s "$HOME/status" ]]; do sleep .1; done'
exit "$(cat "$HOME/status")"
