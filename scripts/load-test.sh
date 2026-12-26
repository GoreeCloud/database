#!/usr/bin/env bash
# Measures the data API on a disposable engine that keeps its data on disk.
# GC_LOAD_SECONDS sets the time for each measurement; the default is 5.
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
export GC_ENGINE_ON_DISK=1
exec "$root/scripts/engine-test.sh" -tags load -run '^TestLoad$|^TestUpload$' -v "$@"
