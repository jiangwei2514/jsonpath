#!/usr/bin/env bash
# Exercise the real Go benchmark filters, including relative Full output paths.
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
require core BenchmarkDatasetQueryJSON/long_ascii
for scale in Small Medium Large; do
    require core "BenchmarkScale/$scale/NegativeSlice/Reader"
done
if grep -q '^BenchmarkScale/Huge/' "$work/core"; then
    fail 'core unexpectedly includes Huge'
fi
require extended BenchmarkScale/Huge/Projection/Reader
require extended BenchmarkDatasetParseJSON/unicode_mixed
require extended BenchmarkDatasetQueryJSON/escape_heavy
require extended BenchmarkDatasetQueryJSON/wide_sameprefix
require extended BenchmarkByteDescendant/Object/2048
require extended BenchmarkByteDescendant/Array/2048
require full BenchmarkEndToEnd/Project/this/Stream
require full BenchmarkQueryOnly/Project/this/QueryValues

for pair in 'core extended' 'extended full'; do
    read -r smaller larger <<<"$pair"
    missing=$(comm -23 "$work/$smaller" "$work/$larger")
    [[ -z "$missing" ]] || fail "$larger missing cases from $smaller: $missing"
done
