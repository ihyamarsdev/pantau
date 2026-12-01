#!/bin/bash
# One CLI call per connection: the client sends its arguments NUL-separated, we run the Obsidian CLI with
# them (no shell evaluation) and stream stdout back. Only the commands Pantau uses are allowed, so a peer on
# the compose network cannot install plugins or run arbitrary Obsidian commands.
mapfile -d '' -t args
case "${args[0]:-}" in
  vaults|vault|files|folders|read|links|backlinks|outline|tags|search|search:context|move|delete|daily:path) ;;
  *) echo "Error: command \"${args[0]:-}\" is not allowed through the Pantau bridge."; exit 0 ;;
esac
exec /opt/obsidian/obsidian --no-sandbox "${args[@]}" 2>/dev/null
