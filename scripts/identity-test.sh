#!/usr/bin/env bash
# Tests both APIs with the engine behind GoreeCloud Identity. The engine is
# disposable: it keeps its data in memory, listens only on this machine, and
# gets a realm, people and secrets that exist for one run.
set -euo pipefail
umask 077
# Its test browser and its approved account rules come from this commit.
IDENTITY_COMMIT=88e5a2aa4df2886c839390e695cdf64861e3e265
IMAGE="${GC_DATABASE_IDENTITY_IMAGE:-quay.io/keycloak/keycloak:26.8.4@sha256:2fb894a2f22d48cecaf538fa7c552e6cbd8958dbd4f39f5c2718fbdf37778b17}"
root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/gc-database-identity.XXXXXX")"
name="gc-database-identity-$(basename "$work" | tr -cd 'A-Za-z0-9')"
cleanup() {
  docker rm -f "$name" >/dev/null 2>&1 || true
  rm -rf -- "$work"
}
trap cleanup EXIT INT TERM

openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj '/CN=localhost' -addext 'subjectAltName=DNS:localhost' \
  -keyout "$work/tls.key" -out "$work/tls.crt" 2>/dev/null
head -c 32 /dev/urandom | base64 | tr -d '\n=+/' > "$work/admin"
printf 'KC_BOOTSTRAP_ADMIN_USERNAME=synthetic-admin\nKC_BOOTSTRAP_ADMIN_PASSWORD=%s\n' "$(cat "$work/admin")" > "$work/env"
mkdir "$work/tls"
cp "$work/tls.key" "$work/tls.crt" "$work/tls/"

docker run -d --name "$name" --user "$(id -u):0" --cap-drop ALL --security-opt no-new-privileges \
  --memory 1500m --cpus 2 --pids-limit 512 -p 127.0.0.1::8443 --env-file "$work/env" -v "$work/tls:/tls:ro" \
  "$IMAGE" start-dev --db=dev-mem --http-enabled=false \
  --https-certificate-file=/tls/tls.crt --https-certificate-key-file=/tls/tls.key >/dev/null
port="$(docker port "$name" 8443/tcp)"
base="https://localhost:${port##*:}"
printf '%s\n' "$base" > "$work/base"

ready=
for _ in $(seq 1 180); do
  if curl -fsS --noproxy '*' --cacert "$work/tls.crt" -o /dev/null "$base/realms/master" 2>/dev/null; then ready=1; break; fi
  [ "$(docker inspect -f '{{.State.Running}}' "$name")" = true ] || break
  sleep 1
done
[ -n "$ready" ] || { docker logs "$name" 2>&1 | tail -n 40 >&2; echo 'the Identity engine did not start' >&2; exit 1; }

git init -q "$work/identity"
git -C "$work/identity" fetch -q --depth 1 https://github.com/GoreeCloud/identity "$IDENTITY_COMMIT"
git -C "$work/identity" checkout -q --detach FETCH_HEAD
printf 'Testing with image %s, revision %s, %s\n' "$IMAGE" \
  "$(docker inspect -f '{{index .Config.Labels "org.opencontainers.image.revision"}}' "$name")" \
  "$(docker exec "$name" sh -c 'cat /opt/identity/version.txt 2>/dev/null || cat /opt/keycloak/version.txt')"
export GC_DATABASE_TEST_IDENTITY="$work" GC_DATABASE_TEST_IDENTITY_SOURCE="$work/identity"
"$root/scripts/engine-test.sh" -tags identity -run '^TestWithTheIdentityEngine$|^TestWithIdentitysAccountRules$' "$@"
