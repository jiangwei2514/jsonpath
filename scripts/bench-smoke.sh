#!/usr/bin/env bash
# Exercise the benchmark filters, relative Full output paths and regression gate.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
unset BENCH_DIR
export LC_ALL=C BENCHTIME=1x COUNT=1
work=$(mktemp -d .bench-smoke.XXXXXXXX)
trap 'rm -rf "$work"' EXIT

fail() { echo "$*" >&2; exit 1; }
for tier in core extended full; do
    scripts/benchstat.sh run "$work/$tier.txt" "$tier" || {
        tail -30 "$work/$tier.txt" >&2
        fail "$tier failed"
    }
    awk '/^Benchmark/ {sub(/-[0-9]+$/, "", $1); print $1}' "$work/$tier.txt" | sort >"$work/$tier"
    duplicates=$(uniq -d "$work/$tier")
    [[ -z "$duplicates" ]] || fail "$tier duplicates: $duplicates"
    echo "$tier: $(wc -l <"$work/$tier") benchmarks"
done

require() {
    grep -Fxq "$2" "$work/$1" || fail "$1 missing $2"
}
require core BenchmarkParse/Filter
require core BenchmarkDecode/ReadJSON
require core BenchmarkRaw/Large/QueryJSONRaw
require core BenchmarkJSONTerminals/Items/First
require core BenchmarkStreamDirect/Name/Values/direct
require core BenchmarkStreamFilter/Projection/Reader/compiled
require core BenchmarkStreamModes/Filter/Stream
require core BenchmarkStreamDescendant/Root/StreamValues
require core BenchmarkStreamDescendant/Root/Raw
require core BenchmarkStreamRootFilter/Before
require core BenchmarkStreamRootFilter/After
require core BenchmarkDatasetQueryJSON/long_ascii
for scale in Small Medium Large; do
    require core "BenchmarkScale/$scale/NegativeSlice/Reader"
done
if grep -Eq '^Benchmark(Scale/Huge/|StreamRootFilter/Full$|ByteRootProjection/|FilterNested/|NumberCompare/)' "$work/core"; then
    fail 'core unexpectedly includes an Extended-only case'
fi
require extended BenchmarkScale/Huge/Projection/Reader
require extended BenchmarkDatasetParseJSON/unicode_mixed
require extended BenchmarkDatasetQueryJSON/escape_heavy
require extended BenchmarkDatasetQueryJSON/wide_sameprefix
require extended BenchmarkByteDescendant/Object/2048
require extended BenchmarkByteDescendant/Array/2048
require extended BenchmarkByteRootProjection/Projected
require extended BenchmarkFilterNested/Miss/Reader
require extended BenchmarkNumberCompare/Collision
require extended BenchmarkStreamRootFilter/Full
require full BenchmarkEndToEnd/Project/this/Stream
require full BenchmarkQueryOnly/Project/this/QueryValues

for pair in 'core extended' 'extended full'; do
    read -r smaller larger <<<"$pair"
    missing=$(comm -23 "$work/$smaller" "$work/$larger")
    [[ -z "$missing" ]] || fail "$larger missing cases from $smaller: $missing"
done

# A statistically significant change from zero has no percentage delta.
# Synthetic samples make the check independent of hardware and timing noise.
for allocs in 0 1; do
    for ((i = 0; i < 8; i++)); do
        printf 'BenchmarkGate-1\t1000\t20 ns/op\t%d B/op\t%d allocs/op\n' "$((8 * allocs))" "$allocs"
    done >"$work/gate-$allocs.txt"
done
export BENCH_MAX_BYTES_REGRESSION=10 BENCH_MAX_ALLOCS_REGRESSION=0
if scripts/benchstat.sh compare "$work/gate-0.txt" "$work/gate-1.txt" >"$work/gate.txt" 2>&1; then
    fail 'comparison accepted an increase from zero allocations'
fi
for metric in B/op allocs/op; do
    grep -Fq "significant regression: Gate-1 $metric: 0 -> " "$work/gate.txt" || {
        tail -30 "$work/gate.txt" >&2
        fail "comparison did not report the $metric increase from zero"
    }
done
scripts/benchstat.sh compare "$work/gate-1.txt" "$work/gate-0.txt" >"$work/gate.txt" 2>&1 || {
    tail -30 "$work/gate.txt" >&2
    fail 'comparison rejected a decrease to zero allocations'
}
