#!/usr/bin/env bash
# Starts, or finishes starting, one development engine on this host. Synthetic
# data only. It is safe to repeat: it never replaces a password, a key or data.
#
#   GC_ENGINE_HOME      data, socket and backup repository
#   GC_ENGINE_SECRETS   private files; pgbackrest.d/key.conf must be there first
set -euo pipefail
umask 077
root="$(cd "$(dirname "$0")/.." && pwd)"
export GC_ENGINE_HOME="${GC_ENGINE_HOME:-$HOME/.local/share/goreecloud/database-development}"
export GC_ENGINE_SECRETS="${GC_ENGINE_SECRETS:-$HOME/.config/gc-database-backup/secrets}"
export GC_ENGINE_IMAGE="${GC_ENGINE_IMAGE:-gc-database-engine:18.7-2.60.2}"
GC_ENGINE_USER="$(id -u):$(id -g)"
export GC_ENGINE_USER
engine=goreecloud-database-development-engine
tool="${GC_DATABASE_TOOL:-$HOME/.local/bin/gc-database}"
stop() { echo "start-development-engine: $*" >&2; exit 3; }

key="$GC_ENGINE_SECRETS/pgbackrest.d/key.conf"
[ -s "$key" ] || stop "make the encryption key first, and save it in your password vault: $key"
[ -x "$tool" ] || stop "build the tool first: go build -trimpath -o $tool ./cmd/gc-database"

mkdir -p "$GC_ENGINE_HOME"/{data,socket,repository}
for role in superuser provisioner backup; do
  [ -s "$GC_ENGINE_SECRETS/$role" ] || head -c 32 /dev/urandom | base64 | tr -d '\n=+/' > "$GC_ENGINE_SECRETS/$role"
done
[ -s "$GC_ENGINE_SECRETS/backup.pgpass" ] ||
  printf '*:*:*:gc_backup:%s\n' "$(cat "$GC_ENGINE_SECRETS/backup")" > "$GC_ENGINE_SECRETS/backup.pgpass"

docker image inspect "$GC_ENGINE_IMAGE" >/dev/null 2>&1 || docker build -q -t "$GC_ENGINE_IMAGE" "$root/deploy/engine" >/dev/null
docker compose -f "$root/deploy/engine/compose.yaml" up -d

sql() { docker exec -i "$engine" sh -c 'PGPASSWORD="$(cat /run/secrets/superuser)" exec psql -XqAt -v ON_ERROR_STOP=1 -h /var/run/postgresql -U postgres "$@"' sh "$@"; }
ready=
for _ in $(seq 1 120); do
  # The first start runs a temporary server, so wait for the final process.
  if [ "$(docker exec "$engine" cat /proc/1/comm 2>/dev/null)" = postgres ] && sql -c 'SELECT 1' >/dev/null 2>&1; then ready=1; break; fi
  sleep 0.5
done
[ -n "$ready" ] || stop "the engine did not become ready; see: docker logs $engine"

has() { [ "$(sql -c "SELECT count(*) FROM pg_roles WHERE rolname = '$1'")" = 1 ]; }
# The container reads each password from its own mount, so none appears on this host's command lines.
script() { docker exec -i "$engine" sh -c 'PGPASSWORD="$(cat /run/secrets/superuser)" exec psql -Xq -h /var/run/postgresql -U postgres -v "$1=$(cat "/run/secrets/$2")" -f -' sh "$1" "$2" < "$3"; }
has gc_provisioner || script provisioner_password provisioner "$root/deploy/bootstrap.sql"
# An engine from before these settings gets them too.
grep '^ALTER SYSTEM SET log_' "$root/deploy/bootstrap.sql" | sql -f -
[ "$(sql -c 'SELECT pg_reload_conf()')" = t ]
has gc_backup || script backup_password backup "$root/deploy/engine/backup-role.sql"

definition="$GC_ENGINE_HOME/engine.json"
printf '{"environment":"synthetic-development","host":"%s","port":5432,"user":"gc_provisioner","password_file":"%s"}\n' \
  "$GC_ENGINE_HOME/socket" "$GC_ENGINE_SECRETS/provisioner" > "$definition"
"$tool" preflight --engine "$definition" >/dev/null || stop "the engine failed preflight; run: $tool preflight --engine $definition"
"$tool" init --engine "$definition" >/dev/null
docker exec "$engine" gc-recovery setup
echo "ready: $definition"
