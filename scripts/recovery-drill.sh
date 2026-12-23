#!/usr/bin/env bash
# Proves backup and recovery with synthetic data. It kills and erases disposable
# engines, then restores them from an encrypted repository. Every container has
# no network, and everything it makes is removed at the end.
set -euo pipefail
umask 077

root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/gc-database-drill.XXXXXX")"
tag="gc-drill-$(basename "$work" | tr -cd 'A-Za-z0-9' | tr 'A-Z' 'a-z')"
image="$tag:local"
# The drill copies backups to another mounted file system. Set these to try real
# storage; it uses only a new folder there and removes it.
drive="${GC_DRILL_MOUNT:-/dev/shm}"
elsewhere="${GC_DRILL_FOLDER:-$drive}/$tag"
readonly ARCHIVE_TIMEOUT=5 # Seconds. This bounds data loss on a quiet engine.

cleanup() {
  local status=$?
  if [ "$status" -ne 0 ]; then
    echo "DRILL FAILED (exit $status)" >&2
    for c in $(docker ps -aq --filter "label=$tag"); do docker logs --tail 25 "$c" >&2 2>&1 || true; done
  fi
  docker ps -aq --filter "label=$tag" | xargs -r docker rm -f >/dev/null 2>&1 || true
  docker image rm -f "$image" >/dev/null 2>&1 || true
  rm -rf -- "$work" "$elsewhere"
}
trap cleanup EXIT

pass() { echo "PASS $*"; }
die() { echo "FAIL $*" >&2; exit 1; }
# Milliseconds since the machine started. The time of day can be set back while
# the drill runs, and a duration would then be negative.
now() { local up; read -r up _ < /proc/uptime; echo "${up/./}0"; }
must_fail() { # description, expected text, command...
  local what="$1" text="$2" out
  shift 2
  if out="$("$@" 2>&1)"; then die "$what: it was allowed"; fi
  grep -qiE "$text" <<<"$out" || die "$what: wrong reason: $out"
  pass "$what"
}

docker build -q -t "$image" "$root/deploy/engine" >/dev/null
(cd "$root" && go build -trimpath -o "$work/gc-database" ./cmd/gc-database)

mkdir -p "$work"/{repo,secrets/pgbackrest.d,wrong/pgbackrest.d}
for role in superuser provisioner backup; do
  head -c 32 /dev/urandom | base64 | tr -d '\n=+/' > "$work/secrets/$role"
done
printf '*:*:*:gc_backup:%s\n' "$(cat "$work/secrets/backup")" > "$work/secrets/backup.pgpass"
box=(docker run --label "$tag" --network none --user "$(id -u):$(id -g)" --read-only --cap-drop ALL
  --security-opt no-new-privileges --memory 768m --cpus 2 --pids-limit 256 --tmpfs '/tmp:rw,nosuid,nodev,size=64m')
"${box[@]}" --rm --entrypoint gc-recovery "$image" new-key > "$work/secrets/pgbackrest.d/key.conf"
"${box[@]}" --rm --entrypoint gc-recovery "$image" new-key > "$work/wrong/pgbackrest.d/key.conf"
cp "$work/secrets/backup.pgpass" "$work/wrong/"

archiving=(-c archive_mode=on -c wal_level=replica -c "archive_timeout=$ARCHIVE_TIMEOUT"
  -c 'archive_command=pgbackrest --stanza=gc archive-push "%p"')

# start NAME REPOSITORY_MODE [POSTGRES OPTIONS]: run an engine on $work/NAME.
start() {
  local name="$1" mode="$2"
  shift 2
  mkdir -p "$work/$name/data" "$work/$name/socket"
  rm -f "$work/$name/socket/".s.PGSQL.*
  docker rm -f "$tag-$name" >/dev/null 2>&1 || true
  "${box[@]}" -d --name "$tag-$name" -v "$work/$name/data:/var/lib/postgresql" \
    -v "$work/$name/socket:/var/run/postgresql" -v "$work/secrets:/run/secrets:ro" -v "$work/repo:/backup:$mode" \
    -e POSTGRES_PASSWORD_FILE=/run/secrets/superuser \
    -e POSTGRES_INITDB_ARGS='--auth-local=scram-sha-256 --auth-host=scram-sha-256' \
    "$image" -c listen_addresses='' "$@" >/dev/null
  printf '{"environment":"synthetic-development","host":"%s","port":5432,"user":"gc_provisioner","password_file":"%s"}\n' \
    "$work/$name/socket" "$work/secrets/provisioner" > "$work/$name/engine.json"
}
# ready NAME: wait until the final server accepts writes, or fail if it stops.
ready() {
  for _ in $(seq 1 600); do
    if [ "$(docker inspect -f '{{.State.Running}}' "$tag-$1")" != true ]; then return 1; fi
    if [ "$(docker exec "$tag-$1" cat /proc/1/comm)" = postgres ] &&
      [ "$(sql "$1" postgres 'SELECT pg_is_in_recovery()' 2>/dev/null)" = f ]; then return 0; fi
    sleep 0.1
  done
  return 1
}
sql() { # engine database statement
  docker exec "$tag-$1" sh -c 'PGPASSWORD="$(cat /run/secrets/superuser)" exec psql -XqAt -v ON_ERROR_STOP=1 -h /var/run/postgresql -U postgres -d "$1" -c "$2"' sh "$2" "$3"
}
script() { # engine secret variable file
  docker exec -i "$tag-$1" sh -c 'PGPASSWORD="$(cat /run/secrets/superuser)" exec psql -Xq -h /var/run/postgresql -U postgres -v "$1=$(cat "/run/secrets/$2")" -f -' sh "$3" "$2" < "$4"
}
recovery() { docker exec "$tag-$1" gc-recovery "${@:2}"; }
restore() { # name secrets-directory [options]
  mkdir -p "$work/$1/data"
  "${box[@]}" --rm --entrypoint gc-recovery -v "$work/$1/data:/var/lib/postgresql" -v "$work/$2:/run/secrets:ro" \
    -v "$work/repo:/backup:ro" "$image" restore "${@:3}"
}
gc() { "$work/gc-database" "$1" --engine "$work/$2/engine.json" "${@:3}"; }
digest() { # Everything the engine holds: roles, settings, schemas, grants and rows.
  docker exec "$tag-$1" sh -c 'PGPASSWORD="$(cat /run/secrets/superuser)" exec pg_dumpall --restrict-key=drill -h /var/run/postgresql -U postgres' | sha256sum | cut -d' ' -f1
}
uuid() { cat /proc/sys/kernel/random/uuid; }
archived() { # Wait until everything written so far is in the repository.
  local wal
  wal="$(sql "$1" postgres "SELECT pg_walfile_name(pg_switch_wal())")"
  for _ in $(seq 1 300); do
    if [ "$(sql "$1" postgres "SELECT coalesce(last_archived_wal >= '$wal', false) FROM pg_stat_archiver")" = t ]; then return; fi
    sleep 0.1
  done
  die 'WAL was not archived in time'
}

echo '== Primary engine with two projects'
start primary rw "${archiving[@]}"
ready primary || die 'the primary did not start'
script primary provisioner provisioner_password "$root/deploy/bootstrap.sql"
script primary backup backup_password "$root/deploy/engine/backup-role.sql"
# Save archiving in the engine too, so a careless restore would inherit it.
sql primary postgres "ALTER SYSTEM SET archive_mode = 'on'"
sql primary postgres "ALTER SYSTEM SET archive_command = 'pgbackrest --stanza=gc archive-push \"%p\"'"
gc init primary >/dev/null
mkdir "$work/migrations"
echo 'CREATE TABLE note (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, body text NOT NULL);' > "$work/migrations/0001_note.sql"
for p in family photos; do
  gc provision primary --operation "$(uuid)" "$p" >/dev/null
  gc migrate primary --operation "$(uuid)" --dir "$work/migrations" "$p" >/dev/null
done
gc issue primary --role app --output "$work/app.json" family >/dev/null
sql primary gc_family "INSERT INTO app.note (body) SELECT 'PLAINTEXT-CANARY ' || i || repeat(md5(i::text), 8) FROM generate_series(1, 20000) i"
for db in gc_family gc_photos gc_control; do
  must_fail "the backup role cannot open $db" 'permission denied' docker exec "$tag-primary" psql -XqAt -h /var/run/postgresql -U gc_backup -d "$db" -c 'SELECT 1'
done

echo '== Encrypted backup'
recovery primary setup
recovery primary backup full >/dev/null
sql primary gc_family "INSERT INTO app.note (body) VALUES ('before the mistake')"
sleep 1.1 # pgBackRest records the end of a backup in whole seconds.
good_time="$(sql primary postgres "SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS.US\"Z\"')")"
sleep 0.2
sql primary gc_family 'DROP TABLE app.note CASCADE'
sql primary gc_photos "INSERT INTO app.note (body) VALUES ('after the mistake')"
archived primary
files=0
while IFS= read -r -d '' f; do
  [ "$(head -c 8 "$f")" = Salted__ ] || die "not encrypted: ${f#"$work"/}"
  files=$((files + 1))
done < <(find "$work/repo" -type f -print0)
[ "$files" -gt 5 ] || die 'the repository is unexpectedly small'
if grep -rqa 'PLAINTEXT-CANARY' "$work/repo"; then die 'project text is readable in the repository'; fi
pass "all $files repository files are encrypted"

echo '== Restore to a chosen time, on a separate engine'
restore pitr secrets --time "$good_time"
start pitr ro
ready pitr || die 'the restored engine did not start'
[ "$(sql pitr gc_family "SELECT count(*) FROM app.note WHERE body = 'before the mistake'")" = 1 ] || die 'the last good row is missing'
[ "$(sql pitr gc_family 'SELECT count(*) FROM app.note')" = 20001 ] || die 'rows are missing'
[ "$(sql pitr gc_photos 'SELECT count(*) FROM app.note')" = 0 ] || die 'a later row was restored'
[ "$(sql pitr postgres 'SHOW archive_mode')" = off ] || die 'the restored engine archives into the source repository'
for p in family photos; do gc verify pitr "$p" >/dev/null || die "$p has drift after the restore"; done
app_password="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["password"])' "$work/app.json")"
[ "$(docker exec -e "PGPASSWORD=$app_password" "$tag-pitr" psql -XqAt -h /var/run/postgresql -U gc_family_app -d gc_family -c 'SELECT count(*) FROM note')" = 20001 ] || die 'the application login does not work'
pass 'the dropped table is back, later changes are not, and isolation is intact'

echo '== Exact copy of the latest state'
recovery primary backup incr >/dev/null
want="$(digest primary)"
archived primary
restore copy secrets
start copy ro
ready copy || die 'the restored engine did not start'
[ "$(digest copy)" = "$want" ] || die 'the restored contents differ'
pass "contents match exactly ($want)"
docker rm -f "$tag-pitr" "$tag-copy" >/dev/null

echo '== Refusals'
must_fail 'a used data directory' 'not empty' restore copy secrets
must_fail 'a wrong encryption key' 'unable to (load|open|decrypt)|cipher|crypto' restore wrongkey wrong
must_fail 'a time without a zone' 'time zone' restore nozone secrets --time '2026-12-22 09:00:00'
chmod 644 "$work/wrong/pgbackrest.d/key.conf"
must_fail 'a key file that others can read' 'mode 0600' restore openkey wrong
rm "$work/wrong/pgbackrest.d/key.conf"
must_fail 'a missing key file' 'missing' restore nokey wrong
mkdir "$work/old"
printf '#!/bin/sh\necho "pgBackRest 2.59.2"\n' > "$work/old/pgbackrest"
chmod 755 "$work/old/pgbackrest"
must_fail 'a pgBackRest version with weak keys' 'too old' "${box[@]}" --rm --entrypoint gc-recovery -v "$work/old:/old:ro" -e PATH=/old:/usr/local/bin:/usr/bin:/bin "$image" status
must_fail 'a time before the first backup' 'unable to find backup set' restore early secrets --time 2020-01-01T00:00:00Z
restore late secrets --time "$(date -u -d tomorrow +%Y-%m-%dT%H:%M:%SZ)" >/dev/null 2>&1
start late ro
if ready late; then die 'an engine started without reaching the chosen time'; fi
# Read the whole log first. grep -q stops early, and pipefail then reports the
# writer's broken pipe as a failure.
docker logs "$tag-late" > "$work/late.log" 2>&1
grep -q 'before configured recovery target was reached' "$work/late.log" || die 'the engine stopped for another reason'
docker rm -f "$tag-late" >/dev/null
pass 'a time after the last change stops the engine instead of guessing'

echo '== Damage in the repository'
victim="$(find "$work/repo/backup" -type f -path '*/bundle/*' -size +200k -print -quit)"
[ -n "$victim" ] || die 'no backup file to damage'
cp -p "$victim" "$work/original"
printf 'DAMAGED!' | dd of="$victim" bs=1 seek=100000 conv=notrunc status=none
must_fail 'damage is found by verify' 'damaged' recovery primary verify
must_fail 'damage is found by restore' 'error' restore damaged secrets
cp -p "$work/original" "$victim"
recovery primary verify >/dev/null || die 'the repaired repository is still reported as damaged'

echo '== Loss of the engine while a project is provisioned'
# How long the work takes differs between machines, and between runs on one
# machine. Start from a measured time, then aim earlier after a kill that came
# too late and later after one that came before the work began. Go on until
# enough kills have hit an operation that was recorded and not finished.
start primary rw "${archiving[@]}"
ready primary || die 'the engine did not restart'
begin="$(now)"
gc provision primary --operation "$(uuid)" crash_timing >/dev/null
span=$(($(now) - begin))
echo "     provisioning takes $span ms here"
interrupted=0 kills=0
while [ "$kills" -lt 8 ] || { [ "$interrupted" -lt 4 ] && [ "$kills" -lt 32 ]; }; do
  part=$((kills % 8 + 1))
  kills=$((kills + 1))
  project="crash_$kills"
  delay="$(printf '%d.%03d' $((span * part / 9 / 1000)) $((span * part / 9 % 1000)))"
  id="$(uuid)"
  # Signal the engine directly: docker kill can take longer than the work.
  engine="$(docker inspect -f '{{.State.Pid}}' "$tag-primary")"
  gc provision primary --operation "$id" "$project" >/dev/null 2>&1 & client=$!
  sleep "$delay"
  kill -KILL "$engine"
  wait "$client" || true
  start primary rw "${archiving[@]}"
  ready primary || die 'the engine did not recover'
  step="$(gc status primary --operation "$id" 2>/dev/null | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d["state"], "after", d["step"])' 2>/dev/null || echo 'not recorded')"
  case "$step" in
    running*) interrupted=$((interrupted + 1)) ;;
    succeeded*) span=$((span * part / 9 + 1)) ;;
    *) span=$((span * 3 / 2)) ;;
  esac
  gc provision primary --operation "$id" "$project" >/dev/null || die "$project did not resume"
  gc verify primary "$project" >/dev/null || die "$project has drift"
  echo "     killed after ${delay}s: $step, then completed"
done
[ "$interrupted" -ge 4 ] || die "only $interrupted of $kills kills interrupted the work; the timing needs adjustment"
pass "$interrupted of $kills kills interrupted provisioning, and every project completed"

echo '== Total loss of the engine under load'
sql primary postgres 'CREATE TABLE beat (id bigint PRIMARY KEY, at timestamptz NOT NULL)'
recovery primary backup full >/dev/null
sql primary postgres "DO \$\$ BEGIN FOR i IN 1..100000 LOOP INSERT INTO beat VALUES (i, clock_timestamp()); COMMIT;
  RAISE NOTICE 'beat % %', i, extract(epoch FROM clock_timestamp()); PERFORM pg_sleep(0.02); END LOOP; END \$\$" > "$work/beats" 2>&1 & writer=$!
sleep 17
size="$(sql primary postgres 'SELECT sum(pg_database_size(oid)) FROM pg_database')"
docker kill -s KILL "$tag-primary" >/dev/null
wait "$writer" || true
begin="$(now)"
docker rm -f "$tag-primary" >/dev/null
rm -rf "$work/primary/data"
restore primary secrets
start primary rw "${archiving[@]}"
ready primary || die 'the engine did not come back'
took=$(($(now) - begin))
read -r acked acked_at < <(sed -n 's/.*beat \([0-9]*\) \([0-9.]*\)$/\1 \2/p' "$work/beats" | tail -n 1)
read -r kept kept_at < <(sql primary postgres "SELECT id || ' ' || extract(epoch FROM at) FROM beat ORDER BY id DESC LIMIT 1")
[ "$(sql primary postgres 'SELECT count(*) = max(id) FROM beat')" = t ] || die 'there is a gap in the restored rows'
lost="$(python3 -c 'import sys; a,b=map(float,sys.argv[1:]); print(f"{max(0.0,a-b):.1f}")' "$acked_at" "$kept_at")"
python3 -c 'import sys; sys.exit(float(sys.argv[1]) > float(sys.argv[2]) + 3)' "$lost" "$ARCHIVE_TIMEOUT" || die "lost $lost s of data; the limit is $ARCHIVE_TIMEOUT s plus archiving time"
for p in family photos crash_8; do gc verify primary "$p" >/dev/null || die "$p has drift"; done
gc provision primary --operation "$(uuid)" after_loss >/dev/null
recovery primary backup full >/dev/null
pass 'the replacement engine serves every project, accepts new work and makes new backups'
echo '== Scheduled operations and a copy on other storage'
python3 - "$work" "$tag" "$image" "$drive" "$elsewhere" <<'PY'
import json, sys
work, tag, image, drive, elsewhere = sys.argv[1:]
mount = [line.split() for line in open("/proc/mounts") if line.split()[1] == drive][-1]
json.dump({"state": f"{work}/state", "repository": f"{work}/repo", "container": f"{tag}-primary", "image": image,
           "secrets": f"{work}/secrets", "scratch": work, "tool": f"{work}/gc-database",
           "copy": {"mount": drive, "fstype": mount[2], "source": mount[0], "path": elsewhere, "min_free_bytes": 1000000000},
           "max_age_hours": {"backup": 26, "copy": 1, "test-restore": 192}}, open(f"{work}/backup.json", "w"))
PY
operate() { python3 -B "$root/deploy/backup/gc-database-backup" --config "$work/backup.json" "$@"; }
must_fail 'status before the first run' 'has never succeeded' operate status
operate enroll >/dev/null
operate backup-full >/dev/null
sql primary gc_photos "INSERT INTO app.note (body) VALUES ('newest change')"
archived primary
operate backup-incr >/dev/null
copied="$(operate copy)"
tested="$(operate test-restore)"
grep -q '^GoreeCloud Database backup OK$' <<<"$(operate status)" || die 'status reports a problem after good runs'
pass "backups ran, were copied, and restored from the copy: $tested"
cp "$work/secrets/pgbackrest.d/key.conf" "$work/key-from-vault.conf"
operate test-restore --key "$work/key-from-vault.conf" >/dev/null || die 'the saved key does not restore the copy'
"${box[@]}" --rm --entrypoint gc-recovery "$image" new-key > "$work/other-key.conf"
must_fail 'a restore with another key' 'docker run failed' operate test-restore --key "$work/other-key.conf"
victim="$(find "$elsewhere/backup" -type f -path '*/bundle/*' -size +200k -print -quit)"
# Replace the file: some network storage refuses a change inside an existing one.
cp "$victim" "$work/damaged-file"
printf 'DAMAGED!' | dd of="$work/damaged-file" bs=1 seek=100000 conv=notrunc status=none
rm "$victim"
cp "$work/damaged-file" "$victim"
must_fail 'a damaged copy' 'is damaged' operate test-restore
must_fail 'status after a failed test' 'test-restore: last run failed' operate status
rm "$elsewhere/gc-database-backup.json"
must_fail 'a copy folder that was replaced' 'not enrolled' operate copy
echo "     $copied"
printf 'MEASURED {"database_bytes":%s,"recovery_seconds":%s,"committed_rows":%s,"restored_rows":%s,"lost_seconds":%s,"archive_timeout_seconds":%s}\n' \
  "$size" "$(python3 -c 'import sys; print(int(sys.argv[1])/1000)' "$took")" "$acked" "$kept" "$lost" "$ARCHIVE_TIMEOUT"
echo 'DRILL PASSED'
