#!/usr/bin/env bash
# Run and compare the benchmarks that guard the byte-slice execution paths.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "${BENCH_DIR:-$root}"

benchstat=golang.org/x/perf/cmd/benchstat@v0.0.0-20261209194708-331cfee220ce
benchtime=${BENCHTIME:-200ms}
count=${COUNT:-8}
time_limit=${BENCH_MAX_TIME_REGRESSION:-20}
bytes_limit=${BENCH_MAX_BYTES_REGRESSION:-10}
allocs_limit=${BENCH_MAX_ALLOCS_REGRESSION:-0}

usage() {
    cat >&2 <<'EOF'
Usage:
  scripts/benchstat.sh run OUTPUT
  scripts/benchstat.sh compare OLD.txt NEW.txt

Environment for run:
  BENCH_DIR   source tree to benchmark (defaults to this script's repository)
  BENCHTIME  -benchtime value (default 200ms)
  COUNT      -count value (default 8)

Environment for compare (percentage thresholds, benchstat significance still applies):
  BENCH_MAX_TIME_REGRESSION   sec/op regression allowed (default 20)
  BENCH_MAX_BYTES_REGRESSION  B/op regression allowed (default 10)
  BENCH_MAX_ALLOCS_REGRESSION allocs/op regression allowed (default 0)
EOF
    exit 2
}

case "${1:-}" in
run)
    [[ $# -eq 2 ]] || usage
    out=$2
    go test -run '^$' -bench '^BenchmarkRaw/(Wildcard|Large)/QueryJSON' \
        -benchmem -benchtime="$benchtime" -count="$count" >"$out"
    go test -run '^$' -bench '^(BenchmarkStreamDirect|BenchmarkJSONTerminals)$' \
        -benchmem -benchtime="$benchtime" -count="$count" >>"$out"
    go test -run '^$' -bench '^(BenchmarkParse|BenchmarkParseJSON)$' \
        -benchmem -benchtime="$benchtime" -count="$count" >>"$out"
    go test -run '^$' -bench '^BenchmarkDecode/(ParseJSON|ReadJSON)$' \
        -benchmem -benchtime="$benchtime" -count="$count" >>"$out"
    ;;
compare)
    [[ $# -eq 3 ]] || usage
    old=$2
    new=$3
    # Keep the human-readable report and a machine-readable copy for the gate.
    go run "$benchstat" "$old" "$new"
    csv=$(mktemp)
    trap 'rm -f "$csv"' EXIT
    go run "$benchstat" -format csv "$old" "$new" >"$csv"
    awk -F, \
        -v time_limit="$time_limit" -v bytes_limit="$bytes_limit" -v allocs_limit="$allocs_limit" '
        $1 == "" { metric = $2; next }
        $1 == "geomean" { next }
        $6 ~ /^\+[0-9.]+%$/ && $7 ~ /^p=/ {
            delta = $6
            sub(/^\+/, "", delta)
            sub(/%$/, "", delta)
            limit = -1
            if (metric == "sec/op") { limit = time_limit }
            if (metric == "B/op") { limit = bytes_limit }
            if (metric == "allocs/op") { limit = allocs_limit }
            if (limit >= 0 && delta + 0 > limit + 0) {
                printf "significant regression: %s %s: +%s%% (limit %s%%, %s)\n", $1, metric, delta, limit, $7 > "/dev/stderr"
                failed = 1
            }
        }
        END { exit failed ? 1 : 0 }
    ' "$csv"
    ;;
*)
    usage
    ;;
esac
