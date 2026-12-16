#!/usr/bin/env bash
# shellcheck disable=SC2034 # constants are used by the scripts sourcing this file
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# Shared helpers for the office02 Sysbox pilot scripts. Sourced only.

OFFICE02_IP="${OFFICE02_IP:-192.168.7.12}"
RUNNER_CONTAINER="${RUNNER_CONTAINER:-daytona-runner-office02}"
SYSBOX_HOST_DIR="${OFFICE02_SYSBOX_DATA_ROOT:-/app/suna-production/daytona-runner-office02-sysbox}"
VOLUME_MOUNT_TARGET="${VOLUME_MOUNT_TARGET:-/srv/daytona-local-volumes}"
SYSBOX_SUBID_BASE=165536
FAILURES=0

pass() { printf 'PASS  %s\n' "$*"; }
warn() { printf 'WARN  %s\n' "$*"; }
failc() {
  printf 'FAIL  %s\n' "$*"
  FAILURES=$((FAILURES + 1))
}
info() { printf 'INFO  %s\n' "$*"; }

# require_office02: every pilot script refuses to run anywhere but office02,
# so it can never be pointed at prod01-prod06 or office01 by mistake.
require_office02() {
  if ! ip -4 -o addr show 2>/dev/null | grep -qF " $OFFICE02_IP/"; then
    echo "refusing to run: this host does not own $OFFICE02_IP (office02 only)" >&2
    exit 3
  fi
  [[ "$(id -u)" == 0 ]] || {
    echo "run as root on office02" >&2
    exit 3
  }
}

# runner_mount_source <destination>: host source of a runner bind mount.
runner_mount_source() {
  docker inspect -f "{{range .Mounts}}{{if eq .Destination \"$1\"}}{{.Source}}{{end}}{{end}}" "$RUNNER_CONTAINER"
}

finish() {
  echo
  if ((FAILURES > 0)); then
    echo "$FAILURES check(s) failed"
    exit 1
  fi
  echo "all checks passed"
  exit 0
}
