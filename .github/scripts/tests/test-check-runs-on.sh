#!/usr/bin/env bash
# Self-test for check-runs-on.sh: it must pass on the real ci.yml and fail on
# copies of ci.yml whose runs-on lines have drifted.
#
# Usage: bash .github/scripts/tests/test-check-runs-on.sh   (from repo root)

set -euo pipefail

CHECK=".github/scripts/check-runs-on.sh"
CI=".github/workflows/ci.yml"

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

pass=0
fail=0

expect() {
  # Optional $4: text the failure output must contain, so a case cannot pass
  # by failing for an unrelated reason.
  local want="$1" name="$2" file="$3" reason="${4:-}" got=0
  bash "$CHECK" "$file" >"$WORK/out" 2>&1 || got=$?
  if { [[ "$want" == pass ]] && [[ $got -eq 0 ]]; } ||
     { [[ "$want" == fail ]] && [[ $got -eq 1 ]] && grep -qF -- "$reason" "$WORK/out"; }; then
    echo "PASS: $name"
    pass=$((pass + 1))
  else
    echo "FAIL: $name (wanted $want, exit $got)"
    sed 's/^/    /' "$WORK/out"
    fail=$((fail + 1))
  fi
}

# Write a copy of ci.yml with the Nth job-level runs-on line (1-based) passed
# through a sed expression.
mutate_nth() {
  local n="$1" expr="$2" out="$3"
  awk -v n="$n" '/^    runs-on:/ { c++; if (c == n) { print "@@MUTATE@@" $0; next } } { print }' "$CI" |
    sed -e "/^@@MUTATE@@/{ s/^@@MUTATE@@//; $expr; }" >"$out"
}

expect pass "current ci.yml" "$CI"

# The fork check removed from one job (the bypass this lint exists to catch).
mutate_nth 3 "s/github.event.pull_request.head.repo.fork/false/" "$WORK/altered.yml"
expect fail "altered expression in one job" "$WORK/altered.yml" "runs-on differs"

# Whitespace-only drift still counts as drift.
mutate_nth 1 "s/ && 'ubuntu-latest'/  \&\& 'ubuntu-latest'/" "$WORK/spacing.yml"
expect fail "whitespace drift" "$WORK/spacing.yml" "runs-on differs"

# A job that hard-codes the self-hosted runner.
mutate_nth 2 "s/runs-on: .*/runs-on: [self-hosted, Linux, X64]/" "$WORK/selfhosted.yml"
expect fail "hard-coded self-hosted" "$WORK/selfhosted.yml" "runs-on differs"

# Block-style runs-on.
mutate_nth 1 "s/runs-on: .*/runs-on:\\
      - self-hosted/" "$WORK/block.yml"
expect fail "block-style runs-on" "$WORK/block.yml" "block-style runs-on is not allowed"

# A job with runs-on removed entirely.
mutate_nth 4 "d" "$WORK/missing.yml"
expect fail "missing runs-on" "$WORK/missing.yml" "has no runs-on"

# A newly pasted job that uses a bare label.
awk '/^  ci-status:/ { print "  new-job:"; print "    runs-on: ubuntu-latest"; print "    steps:"; print "      - run: true"; print "" } { print }' "$CI" >"$WORK/newjob.yml"
expect fail "new job with bare label" "$WORK/newjob.yml" "job \"new-job\" runs-on differs"

# A newly pasted job with the canonical expression is fine.
canon=$(grep -m1 '^    runs-on:' "$CI")
awk -v canon="$canon" '/^  ci-status:/ { print "  new-job:"; print canon; print "    steps:"; print "      - run: true"; print "" } { print }' "$CI" >"$WORK/newjob-ok.yml"
expect pass "new job with canonical expression" "$WORK/newjob-ok.yml"

# A "runs-on:" inside a step's run script is not a job-level runs-on.
awk '/^  shellcheck:/ { s = 1 } s && /^    steps:/ { print; print "      - run: |"; print "          echo runs-on: ubuntu-latest"; s = 0; next } { print }' "$CI" >"$WORK/nested.yml"
expect pass "runs-on text inside a step" "$WORK/nested.yml"

# ci-status is exempt: changing it must not fail.
sed '/^  ci-status:/,$ s/runs-on: ubuntu-latest/runs-on: windows-latest/' "$CI" >"$WORK/exempt.yml"
expect pass "ci-status exempt" "$WORK/exempt.yml"

echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
