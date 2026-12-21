#!/bin/sh
# Seed one Host id and wait. No Project is registered and no daemon is started
# here: the tests register their own Projects and drive every tick themselves
# with `auto watch start --once`, so each case owns its Triggers and Runs.
set -e

: "${HOST_ID:?HOST_ID must be set}"

mkdir -p "$HOME/.auto" /workspace
printf '{"hostId":"%s"}\n' "$HOST_ID" > "$HOME/.auto/host.json"

printf '{"hostId":"%s"}\n' "$HOST_ID" > /tmp/watch-flow-ready.json

exec sleep infinity
