#!/usr/bin/env bash
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# Pre-admission rollback of the office02 Sysbox pilot to the unhardened
# Runner (v0.190.0-issue784-d8795da6-uat) against the SAME Docker data root.
#
#   sudo BASE_COMPOSE=/path/to/office02-runner-compose.yml ./rollback.sh
#
# Sysbox sandboxes cannot run under the old image (it has no sysbox-runc), so
# this refuses to proceed while any exist. Destroy canary sandboxes through
# Daytona first. Once real user sandboxes have been admitted on Sysbox, a
# plain image swap is NOT a valid rollback: evacuate them (snapshot/recreate)
# under a separate decision. The Sysbox data root is left in place.
set -Eeuo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=office02-lib.sh
source "$SCRIPT_DIR/office02-lib.sh"

BASE_COMPOSE="${BASE_COMPOSE:?set BASE_COMPOSE to the office02 Runner compose file (without the Sysbox override)}"
SERVICE="${RUNNER_SERVICE:-runner}"
HEALTH_TIMEOUT="${HEALTH_TIMEOUT:-300}"

require_office02
[[ -f "$BASE_COMPOSE" ]] || {
  echo "BASE_COMPOSE $BASE_COMPOSE not found" >&2
  exit 2
}

echo "== Sysbox sandboxes still present?"
if docker exec "$RUNNER_CONTAINER" docker info >/dev/null 2>&1; then
  sysbox_containers="$(docker exec "$RUNNER_CONTAINER" sh -c 'ids=$(docker ps -aq); [ -z "$ids" ] || docker inspect -f "{{.Name}} {{.HostConfig.Runtime}}" $ids' |
    awk '$2 == "sysbox-runc" {print $1}')"
  if [[ -n "$sysbox_containers" ]]; then
    echo "refusing to roll back: these sandboxes use sysbox-runc and would be stranded:" >&2
    printf '  %s\n' "$sysbox_containers" >&2
    echo "destroy the canaries via Daytona (or evacuate real sandboxes) and re-run" >&2
    exit 4
  fi
  echo "none"
else
  echo "inner dockerd unreachable; continuing (the old image does not need Sysbox state)"
fi

daemon_json="$(runner_mount_source /etc/docker/daemon.json)"
[[ -n "$daemon_json" ]] && echo "daemon.json $daemon_json sha256 $(sha256sum "$daemon_json" | cut -d' ' -f1) (never modified by the Sysbox image)"

echo "== recreate $SERVICE from $BASE_COMPOSE only"
docker compose -f "$BASE_COMPOSE" config --quiet
docker compose -f "$BASE_COMPOSE" up -d --no-deps "$SERVICE"

deadline=$((SECONDS + HEALTH_TIMEOUT))
until [[ "$(docker inspect -f '{{.State.Health.Status}}' "$RUNNER_CONTAINER" 2>/dev/null)" == "healthy" ]]; do
  ((SECONDS < deadline)) || {
    echo "runner not healthy after ${HEALTH_TIMEOUT}s" >&2
    exit 1
  }
  sleep 5
done
echo "runner healthy on $(docker inspect -f '{{.Config.Image}}' "$RUNNER_CONTAINER")"
if docker exec "$RUNNER_CONTAINER" docker info --format '{{json .Runtimes}}' | grep -q sysbox-runc; then
  echo "WARNING: sysbox-runc still registered; the base compose still references the Sysbox image" >&2
  exit 1
fi
echo "rollback complete. $SYSBOX_HOST_DIR was kept for forensics; remove it only after the pilot is closed."
