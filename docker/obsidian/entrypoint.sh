#!/bin/bash
# Runs the Obsidian desktop app headless (Xvfb) on the vault mounted at $OBSIDIAN_VAULT, then serves the
# CLI bridge that the pantau container calls. Obsidian's CLI only works while the app is running.
set -euo pipefail

VAULT="${OBSIDIAN_VAULT:-/vault}"
CONF="$HOME/.config/obsidian"
mkdir -p "$VAULT" "$CONF"

# First start: register the vault as open and enable the CLI (Settings > General > Command line interface).
if [ ! -f "$CONF/obsidian.json" ]; then
  printf '{"vaults":{"pantau00vault0001":{"path":"%s","ts":%s000,"open":true}},"cli":true}\n' "$VAULT" "$(date +%s)" > "$CONF/obsidian.json"
fi

rm -f /tmp/.X99-lock
Xvfb :99 -screen 0 1280x800x24 -nolisten tcp &
export DISPLAY=:99

# Restart the app if it exits (crash or auto-update relaunch).
( while true; do /opt/obsidian/obsidian --no-sandbox --disable-gpu >/tmp/obsidian.log 2>&1 || true; sleep 2; done ) &

exec socat TCP-LISTEN:27124,fork,reuseaddr EXEC:/usr/local/bin/obsidian-bridge
