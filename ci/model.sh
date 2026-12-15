#!/usr/bin/env bash
# The model's pipeline (plan 0042 §5): the framework's tools of the model's
# Makefile (make tools), then its checks (make check): the layout, the
# checks, the acceptance tests with their coverage. In a merge request BASE
# (the target branch, fetched) limits the tests to those the change may
# affect (reasonrd test --affected). The Makefile takes TEST_ARGS.
set -euo pipefail
make tools
export PATH="$(go env GOPATH)/bin:$PATH"
if [ -n "${BASE:-}" ]; then
  git fetch -q origin "$BASE" || true
  make check TEST_ARGS="--affected --base origin/$BASE"
else
  make check
fi
