#!/usr/bin/env bash
# Coverage floor check: fails if the total statement coverage in a Go
# coverage profile is below the floor passed as the second argument.
#
# Usage: scripts/coverage-floor.sh <coverage.out> <floor-percent>
#   scripts/coverage-floor.sh coverage.out 70.0
#
# Parses the profile directly (lines are
# `file:startLine.col,endLine.col numStatements count`; a block counts as
# covered only when count > 0), weighted by numStatements — the same math
# `go tool cover -func` reports, without needing the packages resolvable.
#
# Floor history (never lower a floor; raise only with evidence):
#   65.0  baseline floor, set 2026-11-25 (issue #103)
#   69.1  measured actual total (2026-12-10, full -race run)
#   69.0  floor set one 0.1 below the measurement: timing-dependent tests
#         (internal/api) wobble coverage between 69.0 and 69.1 per run

set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo "usage: $0 <coverage-profile> <floor-percent>" >&2
  exit 2
fi

profile=$1
floor=$2

if [[ ! -f $profile ]]; then
  echo "coverage profile not found: $profile" >&2
  exit 2
fi

total=$(awk 'NR>1 { split($1, a, " "); n=$2; c=$3; stmts+=n; if (c>0) covered+=n }
END { if (stmts>0) printf "%.1f", covered/stmts*100; else print "0.0" }' "$profile")

awk -v t="$total" -v f="$floor" 'BEGIN {
  if (t+0 < f+0) {
    printf "coverage %s%% is below the %s%% floor\n", t, f
    exit 1
  }
  printf "coverage %s%% >= %s%% floor\n", t, f
}'
