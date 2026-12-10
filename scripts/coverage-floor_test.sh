#!/usr/bin/env bash
# Test for scripts/coverage-floor.sh: exercises the floor arithmetic with
# synthetic coverage profiles (no Go build or test run needed).
# Run: bash scripts/coverage-floor_test.sh

set -euo pipefail

dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
script="$(dirname "$0")/coverage-floor.sh"

# A minimal, syntactically valid profile; totals are made up because
# go tool cover -func recomputes them from the per-file lines — so the
# fixture uses real-looking lines whose percentages sum to the wanted total.
fixture() {
  printf 'mode: set\n' > "$dir/$1"
  shift
  while [[ $# -gt 1 ]]; do
    printf '%s:1.2,1.10 1 1\n' "$1" >> "$dir/cov.out.tmp"
    shift 2
  done
}

pass=0
fail=0
expect_ok() { # desc floor
  if bash "$script" "$dir/profile.out" "$2" >/dev/null 2>&1; then
    pass=$((pass+1)); echo "ok   - $1"
  else
    fail=$((fail+1)); echo "FAIL - $1 (expected pass)"
  fi
}
expect_fail() {
  if bash "$script" "$dir/profile.out" "$2" >/dev/null 2>&1; then
    fail=$((fail+1)); echo "FAIL - $1 (expected fail)"
  else
    pass=$((pass+1)); echo "ok   - $1"
  fi
}

# Build a profile whose recomputed total is known: one file, one covered
# statement of one statement → go tool cover reports 100.0%.
printf 'mode: set\nexample.com/pkg/x.go:1.2,1.10 1 1\n' > "$dir/profile.out"

expect_ok   "total 100 >= floor 100"      "100.0"
expect_ok   "total 100 >= floor 70.0"     "70.0"
expect_fail "total 100 < floor 100.1"     "100.1"
expect_ok   "total 100 >= floor 99.9"     "99.9"

# Half-covered: two statements, one covered → 50.0%.
printf 'mode: set\nexample.com/pkg/x.go:1.2,1.10 1 1\nexample.com/pkg/y.go:1.2,1.10 1 0\n' > "$dir/profile.out"
expect_ok   "total 50 >= floor 50"        "50.0"
expect_fail "total 50 < floor 50.1"       "50.1"

# Error paths.
if bash "$script" "$dir/missing.out" 70.0 >/dev/null 2>&1; then
  fail=$((fail+1)); echo "FAIL - missing profile (expected fail)"
else
  pass=$((pass+1)); echo "ok   - missing profile"
fi
if bash "$script" "$dir/profile.out" >/dev/null 2>&1; then
  fail=$((fail+1)); echo "FAIL - missing floor arg (expected fail)"
else
  pass=$((pass+1)); echo "ok   - missing floor arg"
fi

echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
