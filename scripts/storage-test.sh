#!/usr/bin/env bash
# Compares ways to encrypt the engine's storage, on made-up disks with made-up
# data. It needs an administrator, so it runs only on a disposable GitHub machine.
#
#   plain      ext4, for comparison
#   fscrypt    ext4 with an encrypted folder
#   luks       a whole encrypted disk
#   gocryptfs  an encrypted folder through FUSE
set -euo pipefail
[ "${GITHUB_ACTIONS:-}" = true ] && [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ] || {
  echo 'storage-test: runs only on a disposable hosted machine' >&2; exit 1; }
root="$(cd "$(dirname "$0")/.." && pwd)"
image="$(sed -n 's/^FROM //p' "$root/deploy/engine/Dockerfile")"
kinds="${GC_STORAGE_KINDS:-plain fscrypt luks gocryptfs}"
seconds="${GC_STORAGE_SECONDS:-20}"
work="$RUNNER_TEMP/storage"
marker="SYNTHETIC-MARKER-$(head -c 6 /dev/urandom | od -An -tx1 | tr -d ' \n')"
me="$(id -u):$(id -g)"
passed() { echo "PASS $*"; }
failed() { echo "FAIL $*" >&2; exit 1; }
mkdir -p "$work"
umask 077
head -c 32 /dev/urandom > "$work/key"
head -c 32 /dev/urandom > "$work/wrong-key"
hex() { od -An -v -tx1 "$1" | tr -d ' \n'; }
hex "$work/key" > "$work/key.hex"
hex "$work/wrong-key" > "$work/wrong-key.hex"
umask 022

# Every made-up disk is a file on Btrfs, which can copy a file at one instant.
# Such a copy is what a disk holds when the power fails.
truncate -s 40G "$work/outer.img"
mkfs.btrfs -q "$work/outer.img"
mkdir -p "$work/outer"
sudo mount -o loop,nodatacow "$work/outer.img" "$work/outer"
sudo chown "$me" "$work/outer"

disk() { echo "$work/outer/$1.img"; }
at() { echo "$work/at-$1"; }                     # Where the disk is mounted.
folder() { case "$1" in *gocryptfs) echo "$work/clear-$1" ;; *) echo "$(at "$1")/private" ;; esac; }

make_disk() { # KIND
  truncate -s 8G "$(disk "$1")"
  case "$1" in
    fscrypt) mkfs.ext4 -q -O encrypt "$(disk "$1")" ;;
    luks)
      cryptsetup luksFormat -q --type luks2 --key-file "$work/key" "$(disk "$1")"
      sudo cryptsetup open --key-file "$work/key" "$(disk "$1")" storage-luks
      sudo mkfs.ext4 -q /dev/mapper/storage-luks
      sudo cryptsetup close storage-luks ;;
    *) mkfs.ext4 -q "$(disk "$1")" ;;
  esac
  attach "$1"
  sudo chown "$me" "$(at "$1")"
  case "$1" in
    fscrypt)
      sudo fscrypt setup --quiet --all-users "$(at "$1")" >/dev/null
      mkdir "$(folder "$1")"
      # No administrator from here on.
      fscrypt encrypt "$(folder "$1")" --quiet --source=custom_passphrase --name=engine < "$work/key.hex" ;;
    gocryptfs)
      mkdir "$(at "$1")/cipher"
      gocryptfs -init -q -passfile "$work/key.hex" "$(at "$1")/cipher"
      open_folder "$1" "$work/key" ;;
    *) mkdir "$(folder "$1")" ;;
  esac
}

attach() { # NAME: the disk is there, and nothing private is open. LUKS needs its key for this.
  mkdir -p "$(at "$1")"
  case "$1" in
    *luks)
      sudo cryptsetup open --key-file "${2:-$work/key}" "$(disk "$1")" "storage-$1" || return 1
      sudo mount "/dev/mapper/storage-$1" "$(at "$1")" ;;
    *) sudo mount -o loop "$(disk "$1")" "$(at "$1")" ;;
  esac
}

open_folder() { # NAME KEY
  case "$1" in
    # From a pipe, so the key never needs a file. A raw key would need one.
    *fscrypt) fscrypt unlock "$(folder "$1")" --quiet < "$2.hex" ;;
    *gocryptfs)
      mkdir -p "$(folder "$1")"
      gocryptfs -q -allow_other -passfile "$2.hex" "$(at "$1")/cipher" "$(folder "$1")" ;;
  esac
}

detach() { # NAME
  case "$1" in *gocryptfs) fusermount3 -u "$(folder "$1")" ;; esac
  # Closes the folder too: the key goes with the file system.
  sudo umount "$(at "$1")"
  case "$1" in *luks) sudo cryptsetup close "storage-$1" ;; esac
}

engine() { # NAME [docker options]: like deploy/engine/compose.yaml, without archiving.
  local name="$1"
  mkdir -p "$work/socket-$name"
  # With --mount, Docker refuses a folder that does not exist. With -v it would make
  # an empty one, and PostgreSQL would start a new, empty engine in it.
  docker run -d --name "engine-$name" --user "$me" --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
    --memory 1500m --memory-swap 1500m --tmpfs /tmp --mount "type=bind,src=$(folder "$name")/data,dst=/var/lib/postgresql" \
    --mount "type=bind,src=$work/socket-$name,dst=/var/run/postgresql" -e POSTGRES_PASSWORD=synthetic \
    "$image" -c listen_addresses= -c shared_buffers=128MB >/dev/null
}
ready() { # NAME
  for _ in $(seq 240); do
    if [ "$(docker exec "engine-$1" cat /proc/1/comm 2>/dev/null)" = postgres ] && sql "$1" -c 'SELECT 1' >/dev/null 2>&1; then return; fi
    [ "$(docker inspect -f '{{.State.Running}}' "engine-$1")" = true ] || break
    sleep 0.5
  done
  docker logs "engine-$1" 2>&1 | tail -20 >&2
  return 1
}
sql() { local name="$1"; shift; docker exec -i "engine-$name" psql -XqAt -v ON_ERROR_STOP=1 -h /var/run/postgresql -U postgres "$@"; }
rate() { sed -n 's/^tps = \([0-9.]*\).*/\1/p'; }

for kind in $kinds; do
  echo "== $kind"
  make_disk "$kind"
  mkdir "$(folder "$kind")/data"
  engine "$kind"
  ready "$kind" || failed "$kind: the engine does not start"
  sql "$kind" -c "CREATE EXTENSION amcheck; CREATE TABLE secret (id int PRIMARY KEY, words text); INSERT INTO secret SELECT n, '$marker ' || n FROM generate_series(1, 5000) n;
    CREATE TABLE written (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, words text)"
  # These two tools need a user with a name.
  bench() { docker exec -u postgres "engine-$kind" pgbench -h /var/run/postgresql -U postgres "$@" 2>"$work/bench.log" || { cat "$work/bench.log" >&2; return 1; }; }
  bench -i -q -s 30 >/dev/null
  sql "$kind" -c CHECKPOINT
  write="$(bench -c 8 -j 4 -T "$seconds" | rate)"
  alone="$(bench -c 1 -T "$seconds" | rate)"
  read="$(bench -S -c 8 -j 4 -T "$seconds" | rate)"
  printf 'RESULT %s: %.0f changes a second from 8 programs, %.0f from one, %.0f reads\n' "$kind" "$write" "$alone" "$read"

  # The power fails while eight programs write. What the engine confirmed before
  # that instant must be there afterwards.
  for n in 1 2 3; do
    : > "$work/confirmed"
    (while sql "$kind" -c "INSERT INTO written (words) VALUES ('$marker') RETURNING id" >> "$work/confirmed" 2>/dev/null; do :; done) &
    writer=$!
    bench -c 8 -j 4 -T 8 >/dev/null &
    load=$!
    sleep $((n + 3))
    last="$(tail -n 1 "$work/confirmed")"
    cp --reflink=always "$(disk "$kind")" "$(disk "cut-$kind")"
    wait "$load" || failed "$kind: the load stopped early"
    kill "$writer" 2>/dev/null || true
    wait "$writer" 2>/dev/null || true
    [ -n "$last" ] || failed "$kind: nothing was written"
    attach "cut-$kind"
    open_folder "cut-$kind" "$work/key"
    engine "cut-$kind"
    ready "cut-$kind" || failed "$kind: the engine does not come back after a power cut"
    [ "$(sql "cut-$kind" -c "SELECT max(id) >= $last FROM written")" = t ] || failed "$kind: a confirmed change is gone"
    docker exec -u postgres "engine-cut-$kind" pg_amcheck -h /var/run/postgresql -U postgres --heapallindexed postgres >/dev/null || failed "$kind: damaged after a power cut"
    docker rm -f "engine-cut-$kind" >/dev/null
    detach "cut-$kind"
    rm "$(disk "cut-$kind")"
  done
  passed "$kind: three power cuts while writing lose nothing that was confirmed, and damage nothing"

  docker stop -t 60 "engine-$kind" >/dev/null
  docker rm "engine-$kind" >/dev/null
  detach "$kind"
  sync
  found="$(grep -a -c "$marker" "$(disk "$kind")" || true)"
  names="$(grep -a -c pg_wal "$(disk "$kind")" || true)"
  if [ "$kind" = plain ]; then
    [ "$found" -gt 0 ] && [ "$names" -gt 0 ] || failed "plain: the search finds nothing, so it proves nothing"
    passed "plain: anyone with a copy of the disk reads the data"
    attach plain
  else
    [ "$found" = 0 ] && [ "$names" = 0 ] || failed "$kind: $found readable places and $names file names on the disk"
    passed "$kind: a copy of the disk shows neither data nor file names"

    # Closed storage. The engine must not start, and above all not start empty.
    if [ "$kind" = luks ]; then
      attach luks "$work/wrong-key" 2>/dev/null && failed "luks: opened with a wrong key"
    else
      attach "$kind"
      open_folder "$kind" "$work/wrong-key" 2>/dev/null && failed "$kind: opened with a wrong key"
    fi
    if engine "$kind" 2>/dev/null && ready "$kind" 2>/dev/null; then failed "$kind: an engine started without its data"; fi
    docker rm -f "engine-$kind" >/dev/null 2>&1 || true
    passed "$kind: without the key, or with a wrong one, the engine does not start"
    [ "$kind" != luks ] || attach luks
    open_folder "$kind" "$work/key"
  fi
  engine "$kind"
  ready "$kind" || failed "$kind: the engine does not start again"
  [ "$(sql "$kind" -c 'SELECT count(*) FROM secret')" = 5000 ] || failed "$kind: the data is not back"
  docker rm -f "engine-$kind" >/dev/null
  passed "$kind: with the key, everything is back"
  detach "$kind"
done

# Where the key comes from: a small program on another machine in the private
# network. The key itself is never sent, and never lies on this disk.
if command -v clevis >/dev/null; then
  echo '== the key from another machine'
  sudo systemctl start tangd.socket
  port="$(systemctl show tangd.socket -p Listen --value | sed -n 's/.*:\([0-9]*\) .*/\1/p')"
  address="http://127.0.0.1:${port:-80}"
  clevis encrypt tang "{\"url\":\"$address\"}" -y < "$work/key.hex" > "$work/key.jwe"
  grep -a -q "$(head -c 12 "$work/key.hex")" "$work/key.jwe" && failed 'the sealed file holds the key'
  clevis decrypt < "$work/key.jwe" | cmp - "$work/key.hex" || failed 'the key does not come back'
  attach fscrypt
  clevis decrypt < "$work/key.jwe" | fscrypt unlock "$(folder fscrypt)" --quiet || failed 'the sealed key does not open the folder'
  [ -d "$(folder fscrypt)/data/18" ] || failed 'the folder is not readable'
  detach fscrypt
  passed 'the sealed key opens the folder while the other machine answers, without an administrator'
  sudo systemctl stop tangd.socket
  if clevis decrypt < "$work/key.jwe" >/dev/null 2>&1; then failed 'opened although the other machine is off'; fi
  passed 'while the other machine is off, the folder stays closed'
  sudo systemctl start tangd.socket
  sudo sh -c 'rm -f /var/lib/tang/*.jwk /var/lib/tang/.*.jwk /var/db/tang/*.jwk /var/db/tang/.*.jwk'
  if clevis decrypt < "$work/key.jwe" >/dev/null 2>&1; then failed 'opened although the other machine forgot this server'; fi
  passed 'once the other machine deletes its key, a stolen disk stays closed for good'
  attach fscrypt
  open_folder fscrypt "$work/key" || failed 'the paper copy of the key does not work'
  detach fscrypt
  passed 'the copy of the key on paper still opens it'
fi
echo 'STORAGE TEST PASSED'
