#!/usr/bin/env bash
# Measure sampled heap occupancy and RSS, GC cycles, latency and throughput
# for streaming, negative-window and descendant scenarios. Each scenario runs in
# a fresh test process so RSS high-water marks are independent.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
elements=${PEAKMEM_ELEMENTS:-20000}
iterations=${PEAKMEM_ITERATIONS:-5}

if [[ $# -gt 1 ]]; then
    echo "Usage: scripts/peakmem.sh [OUTPUT.json]" >&2
    exit 2
fi

out=${1:-}
if [[ -n "$out" ]]; then
    mkdir -p "$(dirname "$out")"
    out="$(cd "$(dirname "$out")" && pwd)/$(basename "$out")"
    export JSONPATH_MEMORY_OUT="$out"
fi

cd "$root"
export JSONPATH_MEMORY_PROFILE=1
export JSONPATH_MEMORY_ELEMENTS="$elements"
export JSONPATH_MEMORY_ITERATIONS="$iterations"
exec go test -mod=readonly -count=1 -run '^TestPeakMemory$' -v .
