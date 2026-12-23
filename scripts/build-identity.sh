#!/usr/bin/env bash
# Builds GoreeCloud Identity's own server at the commit that identity-test.sh
# tests with, and packs it into a local image. It takes about ten minutes, four
# CPUs and 7 GB of memory. Never push the image: Identity's rights review is open.
#
#   scripts/build-identity.sh [DIRECTORY]   keeps the source and the server archive there
#   GC_DATABASE_IDENTITY_IMAGE=gc-database-identity:own-build scripts/identity-test.sh -v
set -euo pipefail
umask 022
root="$(cd "$(dirname "$0")/.." && pwd)"
commit="$(sed -n 's/^IDENTITY_COMMIT=//p' "$root/scripts/identity-test.sh")"
[[ $commit =~ ^[0-9a-f]{40}$ ]] || { echo 'identity-test.sh names no commit' >&2; exit 1; }
work="$(mktemp -d "${TMPDIR:-/tmp}/gc-database-identity-build.XXXXXX")"
trap 'rm -rf -- "$work"' EXIT INT TERM

git init -q "$work/source"
git -C "$work/source" fetch -q --depth 1 https://github.com/GoreeCloud/identity "$commit"
git -C "$work/source" checkout -q --detach FETCH_HEAD
mkdir "$work/home"
docker run --rm --cpus 4 --memory 7g --user "$(id -u):$(id -g)" --cap-drop ALL --security-opt no-new-privileges \
  -e HOME=/build-home -e MAVEN_OPTS='-Xmx3g -Duser.home=/build-home' -v "$work/home:/build-home" -v "$work/source:/source" -w /source/engines/keycloak \
  eclipse-temurin:21-jdk@sha256:a23dfdaf46f0fed2a5332565fe504fc02cfe0149ca68f6a58722ab96020cf68d \
  ./mvnw -B -ntp -q -pl quarkus/deployment,quarkus/dist -am clean install -DskipTests

archives=("$work"/source/engines/keycloak/quarkus/dist/target/goreecloud-identity-*.zip)
[ "${#archives[@]}" = 1 ] && [ -f "${archives[0]}" ] || { echo 'the build made no single server archive' >&2; exit 1; }
sha256sum "${archives[0]}" | sed 's/ .*//; s/^/server archive sha256 /'
if [ -n "${1:-}" ]; then
  mkdir -p "$1"
  git clone -q "$work/source" "$1/source"
  cp "${archives[0]}" "$1/identity.zip"
fi
mkdir "$work/image"
python3 -m zipfile -e "${archives[0]}" "$work/image/unpacked"
mv "$work"/image/unpacked/* "$work/image/identity"
chmod 755 "$work/image/identity/bin/kc.sh"
cat > "$work/image/Dockerfile" <<'EOF'
FROM eclipse-temurin:21-jre@sha256:29a28010cbba870b62ada5c495c258393aef8476c9ba886059de4901024bbd6b
COPY identity/ /opt/identity/
# Without this, development mode listens only inside the container.
ENV KC_RUN_IN_CONTAINER=true
RUN mkdir -p /opt/identity/data && chmod -R a+rX,g=u /opt/identity
ENTRYPOINT ["/opt/identity/bin/kc.sh"]
EOF
docker build -q --label "org.opencontainers.image.revision=$commit" -t gc-database-identity:own-build "$work/image"
