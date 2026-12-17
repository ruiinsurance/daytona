#!/usr/bin/env bash
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# Runs the Runner docker/runner Go tests (race) on HEAD and on the exact
# production base commit, and fails if HEAD has any failure the base does not.
# The base already carries failures in S3-volume era tests that the
# local-volume-only fork no longer satisfies; those are reported, not hidden.
#
#   apps/runner/sysbox/tests/compare-go-tests.sh <base-commit>
set -euo pipefail

BASE="${1:?base commit required}"
REPO_ROOT="$(git rev-parse --show-toplevel)"
WORK="$(mktemp -d)"
trap 'git -C "$REPO_ROOT" worktree remove --force "$WORK/base" >/dev/null 2>&1 || true; rm -rf "$WORK"' EXIT
PACKAGES=(./pkg/docker/... ./pkg/runner/...)

failures() {
  local dir="$1" out="$2"
  (cd "$dir/apps/runner" && go test -race -count=1 -json "${PACKAGES[@]}" >"$out.json" 2>"$out.stderr") || true
  jq -r 'select(.Action == "fail") | "\(.Package) \(.Test // "<package>")"' "$out.json" | LC_ALL=C sort -u >"$out.failed"
  jq -r 'select(.Action == "pass" and .Test != null) | "\(.Package) \(.Test)"' "$out.json" | LC_ALL=C sort -u >"$out.passed"
}

git -C "$REPO_ROOT" worktree add --detach "$WORK/base" "$BASE" >/dev/null
failures "$REPO_ROOT" "$WORK/head"
failures "$WORK/base" "$WORK/base"

echo "== failures already present at base $BASE"
cat "$WORK/base.failed"
echo "== HEAD: $(wc -l <"$WORK/head.passed") passed, $(wc -l <"$WORK/head.failed") failed"
grep -F 'pkg/docker Test' "$WORK/head.passed" | grep -E 'Sysbox|Runtime|HostConfig|Ping' || true

new_failures="$(LC_ALL=C comm -23 "$WORK/head.failed" "$WORK/base.failed")"
if [[ -n "$new_failures" ]]; then
  echo "== NEW failures on HEAD (regressions):"
  echo "$new_failures"
  jq -r 'select(.Action == "output") | .Output' "$WORK/head.json" | grep -E -B2 -A8 -- '--- FAIL' | head -200
  exit 1
fi
echo "no regressions versus $BASE"
