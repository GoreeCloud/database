#!/usr/bin/env bash
# Tests the data API's container with a real installation of GoreeCloud Identity.
# Give it a checkout of GoreeCloud/identity and the server archive that was built
# from it; scripts/build-identity.sh can keep both. About three minutes.
#
#   GC_IDENTITY_SOURCE=... GC_IDENTITY_ARCHIVE=... scripts/whole-path-test.sh
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
[ -f "${GC_IDENTITY_SOURCE:?}/deploy/identity.py" ] && [ -f "${GC_IDENTITY_ARCHIVE:?}" ] || {
  echo 'whole-path-test: the checkout or the archive is missing' >&2; exit 1; }
export GC_ENGINE_RUN="$root/scripts/whole-path-test.py"
"$root/scripts/engine-test.sh"
