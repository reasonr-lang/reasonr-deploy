#!/usr/bin/env bash
# The platform's pipeline (plan 0042 §5): the framework's tools and the
# parts the platform pins (make tools deps), then its checks (make check,
# or the targets TARGETS): the image, every configuration against the
# model, every environment's description (reasonr-deploy check), the
# model's tests on the image.
set -euo pipefail
make tools
export PATH="$(go env GOPATH)/bin:$PATH"
make deps
make ${TARGETS:-check}
