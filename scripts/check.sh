#!/usr/bin/env bash
# The one home for "green": every check a change must pass before it is
# done. CI (.github/workflows/ci.yml) and the release pipeline
# (.github/workflows/release.yml) both run this script, and so should you
# before pushing — the recipe lives here, nowhere else.
#
# Run: scripts/check.sh

set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

step() { echo "== $1"; }

step "build"
go build ./...

step "vet"
go vet ./...

step "gofmt"
unformatted="$(gofmt -l .)"
if [ -n "$unformatted" ]; then
  echo "unformatted files:" >&2
  echo "$unformatted" >&2
  exit 1
fi

step "coverage-floor test"
bash scripts/coverage-floor_test.sh

step "frontend tests (node)"
node --test web/static/riply/test/*.test.mjs

step "test (race)"
go test -race -coverprofile=coverage.out ./...

step "coverage floor"
bash scripts/coverage-floor.sh coverage.out "${COVERAGE_FLOOR:-69.0}"
