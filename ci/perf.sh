#!/usr/bin/env bash
# The model's performance pipeline (compiler plan 0052, P5): on each change
# a smoke run of the *.perf.rr tests and the microbenchmarks of the
# acceptance tests' when steps; nightly (NIGHTLY=1) a load against the base
# report kept from the last nightly run. The reports go to perf/ (the
# pipeline keeps them as artifacts): a check that fails, or a step 20 %
# slower than its baseline, fails the job. The Makefile's tools first.
set -euo pipefail
make tools
export PATH="$(go env GOPATH)/bin:$PATH"
MODEL="${MODEL:-src}"
mkdir -p perf
base_bench=()
[ -f perf-base/bench.json ] && base_bench=(--baseline perf-base/bench.json)
reasonrd test --bench --bench-time "${BENCH_TIME:-200ms}" --format json "${base_bench[@]}" "$MODEL" > perf/bench.json
if [ "${NIGHTLY:-}" = "1" ]; then
  base_load=()
  [ -f perf-base/load.json ] && base_load=(--baseline perf-base/load.json)
  reasonrd perf load --rate "${RATE:-100/s}" --duration "${DURATION:-15m}" --ramp "${RAMP:-2m}" --format json "${base_load[@]}" "$MODEL" > perf/load.json
  reasonrd perf stress --rate "${STRESS_RATE:-20/s}" --duration 30s --format json "$MODEL" > perf/stress.json || true # it breaks by design: the report says where
else
  reasonrd perf smoke --format json "$MODEL" > perf/smoke.json
fi
