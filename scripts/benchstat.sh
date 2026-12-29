#!/usr/bin/env bash
# Run and compare the benchmark tiers that guard performance regressions.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "${BENCH_DIR:-$root}"

benchstat=golang.org/x/perf/cmd/benchstat@v0.0.0-20261209194708-331cfee220ce
benchtime=${BENCHTIME:-200ms}
count=${COUNT:-8}
tier=${BENCH_TIER:-core}
time_limit=${BENCH_MAX_TIME_REGRESSION:-20}
bytes_limit=${BENCH_MAX_BYTES_REGRESSION:-10}
allocs_limit=${BENCH_MAX_ALLOCS_REGRESSION:-0}

# Core runs on every pull request: parsing, common projections, filters,
# negative windows and representative sizes. Patterns are matched against
# slash-separated benchmark names, so each component is anchored independently.
core_patterns=(
    '^BenchmarkParse$'
    '^BenchmarkParseJSON$'
    '^BenchmarkDecode$/^(ParseJSON|ReadJSON)$'
    '^BenchmarkRaw/^(Wildcard|Large)$/^QueryJSON'
    '^BenchmarkJSONTerminals$'
    '^BenchmarkStreamDirect$/^(Name|Chain|Items|Root)$/^(Nodes|Values|Raw)$/^.*$'
    '^BenchmarkStreamFilter$/^(Projection|Raw)$/^(Reader|JSON)$/^(compiled|generic)$'
    '^BenchmarkStreamModes$/^(Wildcard|Index|Slice|Filter)$/^(Stream|StreamValues)$'
    '^BenchmarkStreamDescendant$/^(Root|PerElement)$/^(Stream|StreamValues)$'
    '^BenchmarkStreamDescendant$/^Root$/^Raw$'
    '^BenchmarkStreamRootFilter$/^(Before|After)$'
    '^BenchmarkDataset(ParseJSON|QueryJSON)$/^(long_ascii|pretty_whitespace)$'
    '^BenchmarkScale$/^(Small|Medium|Large)$/^(ParseJSON|Projection|Filter|NegativeSlice|NegativeSliceEnd|Descendant)$/^(Decode|QueryJSON|Reader)$'
)

# Extended runs on a schedule: wide objects, Unicode, escape-heavy strings,
# negative-window edge cases and the Huge scale. It includes Core.
extended_patterns=(
    '^BenchmarkDataset(ParseJSON|QueryJSON)$/^(unicode_mixed|escape_heavy|wide_sameprefix|wide_varied)$'
    '^BenchmarkStreamFilter$/^(Wide|Compound)$/^(Reader|JSON)$/^(compiled|generic)$'
    '^BenchmarkStreamModes$/^(Indexes|NegativeIndex|SliceEnd|SliceStart)$/^(Stream|StreamValues)$'
    '^BenchmarkStreamDescendant$/^(PerElementDeep|PerElementFilter)$/^(Stream|StreamValues)$'
    '^BenchmarkStreamDirect$/^(NameLast|Missing|Slice|SliceStep|SliceNegEnd|SliceNegStart|NegativeIndex|Pending|WindowMissing|Indexes|One)$/^(Nodes|Values|Raw)$/^.*$'
    '^BenchmarkStreamName$'
    '^BenchmarkStreamQueryJSON$'
    '^BenchmarkStreamKeptTail$'
    '^BenchmarkStreamKeys$'
    '^BenchmarkRaw$/^(Filter|FilterWide|FilterWhole)$/^.*$'
    '^BenchmarkRaw$/^(Wildcard|Large)$/^(StreamRaw|StreamValues)$'
    '^Benchmark(Filter|FilterNested|NumberCompare)$'
    '^BenchmarkStreamRootFilter$/^Full$'
    '^BenchmarkByte(RootProjection|Descendant)$'
    '^BenchmarkScale$/^Huge$/^.*$/^.*$'
    '^BenchmarkScale$/^(Small|Medium|Large)$/^(Projection|Filter|Descendant)$/^ParseJSONAndQuery$'
    '^BenchmarkScale$/^(Small|Medium|Large)$/^(Projection|Filter)$/^RawReader$'
)

usage() {
    cat >&2 <<'EOF'
Usage:
  scripts/benchstat.sh run OUTPUT [core|extended|full]
  scripts/benchstat.sh compare OLD.txt NEW.txt

Environment for run:
  BENCH_DIR   source tree to benchmark (defaults to this script's repository)
  BENCH_TIER  core, extended or full (default core)
  BENCHTIME   -benchtime value (default 200ms)
  COUNT       -count value (default 8)

Tiers:
  core      Every PR: parsing, common projections, filters and windows
  extended  Scheduled: core plus wide, Unicode, escape and window cases
  full      Before a release: every root benchmark plus the benchmarks module

Environment for compare (percentage thresholds, benchstat significance still applies):
  BENCH_MAX_TIME_REGRESSION   sec/op regression allowed (default 20)
  BENCH_MAX_BYTES_REGRESSION  B/op regression allowed (default 10)
  BENCH_MAX_ALLOCS_REGRESSION allocs/op regression allowed (default 0)
EOF
    exit 2
}

run_patterns() {
    local out=$1
    shift
    local pattern
    for pattern in "$@"; do
        go test -mod=readonly -run '^$' -bench "$pattern" \
            -benchmem -benchtime="$benchtime" -count="$count" >>"$out"
    done
}

case "${1:-}" in
run)
    if [[ $# -ne 2 && $# -ne 3 ]]; then
        usage
    fi
    out=$2
    tier=${3:-$tier}
    : >"$out"
    case "$tier" in
    core)
        run_patterns "$out" "${core_patterns[@]}"
        ;;
    extended)
        run_patterns "$out" "${core_patterns[@]}" "${extended_patterns[@]}"
        ;;
    full)
        go test -mod=readonly -run '^$' -bench . \
            -benchmem -benchtime="$benchtime" -count="$count" >>"$out"
        if [[ -d benchmarks ]]; then
            (
                cd benchmarks
                go test -mod=readonly -run '^$' -bench '^(BenchmarkEndToEnd|BenchmarkQueryOnly)$' \
                    -benchmem -benchtime="$benchtime" -count="$count"
            ) >>"$out"
        fi
        ;;
    *)
        echo "unknown benchmark tier: $tier" >&2
        usage
        ;;
    esac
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
        $7 ~ /^p=/ {
            limit = -1
            if (metric == "sec/op") { limit = time_limit }
            if (metric == "B/op") { limit = bytes_limit }
            if (metric == "allocs/op") { limit = allocs_limit }
            if (limit < 0) { next }
            # benchstat uses "?" when a significant change starts at zero.
            if ($6 == "?" && $2 == "0" && $4 + 0 > 0) {
                printf "significant regression: %s %s: 0 -> %s (no finite percentage, %s)\n", $1, metric, $4, $7 > "/dev/stderr"
                failed = 1
            } else if ($6 ~ /^\+[0-9.]+%$/) {
                delta = substr($6, 2, length($6) - 2)
                if (delta + 0 > limit + 0) {
                    printf "significant regression: %s %s: +%s%% (limit %s%%, %s)\n", $1, metric, delta, limit, $7 > "/dev/stderr"
                    failed = 1
                }
            }
        }
        END { exit failed ? 1 : 0 }
    ' "$csv"
    ;;
*)
    usage
    ;;
esac
