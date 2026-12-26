#!/usr/bin/env bash
# Runs the integration tests against a disposable PostgreSQL engine. The engine
# has no network, keeps its data in memory, and is reachable only by a private
# Unix socket. It holds synthetic data only.
set -euo pipefail
umask 077
IMAGE="${GC_DATABASE_ENGINE_IMAGE:-postgres:18.7-bookworm@sha256:e742a2668255221388004f3a42b6150a2103f5054ab3a4a93ae9e4f01e551c35}"
root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/gc-database-engine.XXXXXX")"
name="gc-database-test-$(basename "$work" | tr -cd 'A-Za-z0-9')"
cleanup() {
  docker rm -f "$name" >/dev/null 2>&1 || true
  rm -rf -- "$work"
}
trap cleanup EXIT INT TERM

mkdir "$work/socket" "$work/secrets"
for role in superuser provisioner; do
  head -c 32 /dev/urandom | base64 | tr -d '\n=+/' > "$work/secrets/$role"
done
user="$(id -u):$(id -g)"
storage=(--tmpfs "/var/lib/postgresql:rw,nosuid,nodev,mode=0700,uid=$(id -u),gid=$(id -g),size=1200m")
if [ -n "${GC_ENGINE_ON_DISK:-}" ]; then
  mkdir "$work/data"
  storage=(-v "$work/data:/var/lib/postgresql")
fi
docker run -d --name "$name" --network none --user "$user" --read-only \
  --cap-drop ALL --security-opt no-new-privileges --memory 1536m --cpus 2 --pids-limit 256 \
  "${storage[@]}" \
  --tmpfs /tmp:rw,nosuid,nodev,noexec,size=16m \
  -v "$work/socket:/var/run/postgresql" -v "$work/secrets:/run/secrets:ro" \
  -v "$root/deploy/bootstrap.sql:/bootstrap.sql:ro" \
  -e POSTGRES_PASSWORD_FILE=/run/secrets/superuser \
  -e POSTGRES_INITDB_ARGS="--auth-local=scram-sha-256 --auth-host=scram-sha-256" \
  "$IMAGE" -c listen_addresses='' -c log_statement=ddl >/dev/null

ready=
for _ in $(seq 1 60); do
  # The image restarts once after its setup, so wait for the final server.
  docker logs "$name" > "$work/engine.log" 2>&1
  if grep -q 'PostgreSQL init process complete' "$work/engine.log" &&
    docker exec "$name" pg_isready -q -U postgres -h /var/run/postgresql; then ready=1; break; fi
  sleep 1
done
[ -n "$ready" ] || { docker logs "$name" >&2; echo 'engine did not start' >&2; exit 1; }
docker exec "$name" sh -c 'PGPASSWORD="$(cat /run/secrets/superuser)" psql -X -q -h /var/run/postgresql -U postgres \
  -v provisioner_password="$(cat /run/secrets/provisioner)" -f /bootstrap.sql'

config() {
  printf '{"environment":"synthetic-development","host":"%s","port":5432,"user":"%s","password_file":"%s"}\n' \
    "$work/socket" "$1" "$work/secrets/$2"
}
config gc_provisioner provisioner > "$work/engine.json"
config postgres superuser > "$work/superuser.json"
export GC_DATABASE_TEST_ENGINE="$work/engine.json" GC_DATABASE_TEST_SUPERUSER="$work/superuser.json"
cd "$root"
status=0
if [ -n "${GC_ENGINE_RUN:-}" ]; then # Another test that needs this engine.
  "$GC_ENGINE_RUN" "$@" || status=$?
else
# One package at a time: some tests weaken the shared engine on purpose.
go test -p 1 -count=1 -timeout 5m "$@" ./internal/control/ ./internal/api/ ./internal/admin/ ./cmd/gc-database/ || status=$?
fi
# Errors carry stored values. The program sees them; the log must not. DDL logging
# keeps the whole text of a DDL command, so these tests put no value in one.
marker="SYNTHETIC-VALUE-$(basename "$work")"
fails() { # NAME SQL [SQL TO RUN FIRST]
  local out
  out="$(docker exec "$name" sh -c 'PGPASSWORD="$(cat /run/secrets/superuser)" exec psql -XqAt -v ON_ERROR_STOP=1 -h /var/run/postgresql -U postgres -c "$1" -c "$2"' sh "${3:-SELECT 1}" "$2" 2>&1)" &&
    { echo "this should have failed: $1" >&2; status=1; }
  case "$out" in *"$marker"*) ;; *) echo "the program did not see its error: $1" >&2; status=1 ;; esac
}
fails 'a wrong type' "SELECT '$marker'::uuid"
fails 'a duplicate' "INSERT INTO t VALUES ('$marker'), ('$marker')" 'CREATE TEMP TABLE t (v text UNIQUE)'
fails 'a refused row' "INSERT INTO t VALUES ('$marker', 0)" 'CREATE TEMP TABLE t (v text, n int CHECK (n > 0))'
fails 'an own message' "DO \$\$ BEGIN RAISE EXCEPTION '$marker'; END \$\$"
fails 'a warning' "DO \$\$ BEGIN RAISE WARNING '$marker'; PERFORM 1/0; END \$\$"

# No plaintext password may reach the engine log, even with DDL logging on.
docker logs "$name" > "$work/engine.log" 2>&1
for role in superuser provisioner; do
  if grep -qFf "$work/secrets/$role" "$work/engine.log"; then
    echo "the $role password reached the engine log" >&2; status=1
  fi
done
if grep "PASSWORD '" "$work/engine.log" | grep -v "PASSWORD 'SCRAM-SHA-256" > "$work/plain.log"; then
  echo 'a plaintext password reached the engine log' >&2; status=1
fi
if grep -qF "$marker" "$work/engine.log"; then echo 'a stored value reached the engine log' >&2; status=1; fi
grep -q "PASSWORD 'SCRAM-SHA-256" "$work/engine.log" || { echo 'DDL logging was not active' >&2; status=1; }
if [ "$status" -ne 0 ]; then tail -n 60 "$work/engine.log" >&2; fi
exit "$status"
