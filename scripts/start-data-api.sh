#!/usr/bin/env bash
# Builds the data API's container and starts it, or replaces it with this version.
# docs/DATA-API.md says what must exist first. Synthetic data only.
#
#   GC_API_HOME          config/ with api.json, the logins and the Identity key
#   GC_ENGINE_SOCKET     the engine's socket directory
#   GC_IDENTITY_NETWORK  Identity's private network for services
set -euo pipefail
umask 077
root="$(cd "$(dirname "$0")/.." && pwd)"
export GC_API_HOME="${GC_API_HOME:-$HOME/.local/share/goreecloud/database-api}"
export GC_ENGINE_SOCKET="${GC_ENGINE_SOCKET:-$HOME/.local/share/goreecloud/database-development/socket}"
export GC_IDENTITY_NETWORK="${GC_IDENTITY_NETWORK:-goreecloud-identity-services}"
export GC_API_IMAGE="${GC_API_IMAGE:-gc-database-api:local}"
GC_API_USER="$(id -u):$(id -g)"
export GC_API_USER
stop() { echo "start-data-api: $*" >&2; exit 3; }

[ -f "$GC_API_HOME/config/api.json" ] || stop "write the configuration first: $GC_API_HOME/config/api.json"
[ -d "$GC_ENGINE_SOCKET" ] || stop "the engine's socket directory does not exist: $GC_ENGINE_SOCKET"
[ "$(docker network inspect -f '{{.Internal}}' "$GC_IDENTITY_NETWORK" 2>/dev/null)" = true ] ||
  stop "Identity's private network for services is missing: $GC_IDENTITY_NETWORK"
mkdir -p "$GC_API_HOME/socket"
chmod 700 "$GC_API_HOME" "$GC_API_HOME/config" "$GC_API_HOME/socket"

work="$(mktemp -d "${TMPDIR:-/tmp}/gc-database-api.XXXXXX")"
trap 'rm -rf -- "$work"' EXIT INT TERM
(cd "$root" && CGO_ENABLED=0 go build -trimpath -o "$work/gc-database" ./cmd/gc-database)
chmod 755 "$work/gc-database"
docker build -q -t "$GC_API_IMAGE" -f "$root/deploy/api/Dockerfile" "$work" >/dev/null
docker compose -f "$root/deploy/api/compose.yaml" up -d --wait --wait-timeout 60 ||
  stop "the API did not become ready; see: docker compose -f $root/deploy/api/compose.yaml logs"
echo "ready: $GC_API_HOME/socket/api.sock"
