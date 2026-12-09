#!/usr/bin/env bash
# The pre-merge gate every homelab Go repo runs as ci/check.sh, in CI and
# locally (`make check`), and the gate agents run before calling work
# done (TODO #114). Canonical copy: golang-common/lint/check.sh; repos
# copy it and add their own steps at the end (generated code, chart
# render, integration tags).
set -euo pipefail
cd "$(dirname "$0")/.."

LINT="go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0"
BASE="${CHECK_BASE:-origin/main}"

echo "--- vet"
go vet ./...

echo "--- lint"
$LINT run --disable paralleltest,tparallel ./...

# Ratchet: new or changed tests must be parallel; old ones don't block.
if git rev-parse --verify -q "$BASE" >/dev/null; then
  echo "--- lint: parallel tests (changes since $BASE)"
  $LINT run --enable-only paralleltest,tparallel --new-from-merge-base "$BASE" ./...
else
  echo "--- lint: parallel tests skipped ($BASE not found; fetch with depth 0)"
fi

echo "--- no ticket numbers in Go comments"
# Follow-up work lives in TODO.md, and its numbers get reused, so a
# comment citing one goes stale. Cite the design doc section instead.
if git grep -nE '//.*#[0-9]{2,}\b' -- '*.go' ':!*.gen.go' ':!**/openapi/**'; then
  echo "remove the ticket references above (cite a design § or nothing)" >&2
  exit 1
fi

echo "--- unit tests"
# -race needs cgo and a C compiler. The in-cluster runner pools of the Go
# repos use argoapps-homelab's actions-runner-cgo image (gcc + libc6-dev);
# elsewhere without gcc the tests still run, just without the detector.
race=()
if [ "$(go env CGO_ENABLED)" = 1 ] && command -v gcc >/dev/null; then race=(-race); fi
if [ ${#race[@]} -gt 0 ]; then echo "    with -race"; else echo "    WITHOUT -race (no cgo or no gcc)"; fi
go test "${race[@]}" -count=1 ./...
