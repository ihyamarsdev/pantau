#!/bin/sh
# `obsidian` inside the pantau container: forwards the CLI call to the obsidian service (see docker-compose.yml).
set -e
for a in "$@"; do printf '%s\0' "$a"; done | socat -t 30 - "TCP:${OBSIDIAN_BRIDGE:-obsidian:27124}"
