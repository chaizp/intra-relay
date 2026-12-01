#!/bin/sh
# Change GATEWAY_ADMIN_TOKEN in the environment before starting in production.
set -eu
cd "$(dirname "$0")"
exec ./intra-relay-linux-amd64 --listen "${GATEWAY_LISTEN:-:8080}" --data "${GATEWAY_DATA_FILE:-./gateway-data.json}"
