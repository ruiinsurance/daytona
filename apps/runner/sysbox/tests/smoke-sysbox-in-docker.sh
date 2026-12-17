#!/usr/bin/env bash
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# Disposable-host smoke test for the Sysbox-hardened Runner image topology:
# trusted privileged outer Runner -> sysbox-mgr/sysbox-fs + dockerd -> an
# unprivileged sysbox-runc "sandbox" -> nested dockerd -> an inner
# --privileged container. Uses a stub daytona-runner (HTTP 200 on :3003).
#
# NEVER run on prod01-prod06, office01 or office02: it builds images and
# starts privileged containers. Intended for CI (GitHub-hosted runners) or a
# throwaway VM. All SysRq checks only *open* the file; nothing is written.
#
#   sudo apps/runner/sysbox/tests/smoke-sysbox-in-docker.sh          # host fs
#   sudo apps/runner/sysbox/tests/smoke-sysbox-in-docker.sh --xfs    # XFS pquota loopback (office02 layout)
set -Eeuo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../.." && pwd)"
FIXTURES="$REPO_ROOT/apps/runner/sysbox/tests/fixtures"
XFS=0
[[ "${1:-}" == "--xfs" ]] && XFS=1
BASE_TAG="daytona-runner-sysbox-base:smoke"
IMAGE_TAG="daytona-runner-sysbox-smoke:local"
RUNNER="sysbox-smoke-runner"
SANDBOX_ID="66666666-6666-4666-8666-666666666666"
RESTORED_ID="77777777-7777-4777-8777-777777777777"
VOLUME_ID="01932f6e-9df2-7b10-bb66-e198b7c8834a"
INNER_DIND_IMAGE="docker:28.5.2-dind-alpine3.22"
INNER_BUSYBOX_IMAGE="busybox:1.36.1"
SYSBOX_SUBID_BASE=165536
WORK="$(mktemp -d /var/tmp/sysbox-smoke.XXXXXX)"
ROOT=""

[[ "$(id -u)" == 0 ]] || {
  echo "run as root (needs loop mounts and host-side ownership checks)" >&2
  exit 2
}

step() { printf '\n=== %s\n' "$*"; }
fail() {
  printf 'SMOKE FAIL: %s\n' "$*" >&2
  docker logs --tail 200 "$RUNNER" >&2 2>/dev/null || true
  exit 1
}
in_runner() { docker exec "$RUNNER" "$@"; }

cleanup() {
  docker rm -f "$RUNNER" "$RUNNER-negative" >/dev/null 2>&1 || true
  if [[ -n "$ROOT" ]] && mountpoint -q "$ROOT"; then
    umount -l "$ROOT" || true
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT

wait_healthy() {
  local deadline=$((SECONDS + ${1:-420})) status
  while ((SECONDS < deadline)); do
    status="$(docker inspect -f '{{.State.Status}} {{if .State.Health}}{{.State.Health.Status}}{{end}}' "$RUNNER" 2>/dev/null || echo missing)"
    case "$status" in
      "running healthy") return 0 ;;
      exited* | dead* | missing) fail "runner container is $status" ;;
    esac
    sleep 3
  done
  fail "runner not healthy in time (last: $status)"
}

start_runner() {
  docker run -d --name "$RUNNER" --privileged --cgroupns private \
    --stop-timeout 300 \
    -v "$ROOT/docker:/var/lib/docker" \
    -v "$ROOT/sysbox:/var/lib/sysbox" \
    -v "$ROOT/volumes:/mnt:rshared" \
    -v "$FIXTURES/runner-daemon.json:/etc/docker/daemon.json:ro" \
    -e LOCAL_VOLUME_ROOT=/mnt \
    "$IMAGE_TAG" >/dev/null
}

# ------------------------------------------------------------------ build ---
step "build runner-sysbox-base and stub image"
mount_s3_sha="$(sha256sum "$FIXTURES/mount-s3" | cut -d' ' -f1)"
build_args=(--build-arg "MOUNT_S3_SHA256=$mount_s3_sha")
if [[ -n "${APT_SNAPSHOT+x}" ]]; then
  build_args+=(--build-arg "APT_SNAPSHOT=$APT_SNAPSHOT")
fi
docker buildx build --load --target runner-sysbox-base -t "$BASE_TAG" \
  --build-context "suna-runner=$FIXTURES" "${build_args[@]}" \
  -f "$REPO_ROOT/apps/runner/Dockerfile" "$REPO_ROOT"
printf 'FROM %s\nCOPY --chmod=0755 stub-daytona-runner /usr/local/bin/daytona-runner\n' "$BASE_TAG" |
  docker build -q -t "$IMAGE_TAG" -f - "$FIXTURES" >/dev/null
docker run --rm --entrypoint cat "$IMAGE_TAG" /usr/share/daytona-sysbox/binaries.sha256

# ---------------------------------------------------------------- storage ---
step "prepare storage (xfs=$XFS)"
if ((XFS)); then
  truncate -s 16G "$WORK/xfs.img"
  mkfs.xfs -q -n ftype=1 "$WORK/xfs.img"
  ROOT="$WORK/xfs"
  mkdir -p "$ROOT"
  mount -o loop,pquota "$WORK/xfs.img" "$ROOT"
  mount --make-rshared "$ROOT"
  [[ "$(stat -f -c %T "$ROOT")" == "xfs" ]] || fail "loopback is not XFS"
else
  ROOT="$WORK/host"
  mkdir -p "$ROOT"
fi
mkdir -p "$ROOT/docker" "$ROOT/sysbox" "$ROOT/volumes"
WS="$ROOT/volumes/daytona-volume-$VOLUME_ID/sandboxes/$SANDBOX_ID/workspace"
RESTORED="$ROOT/volumes/daytona-volume-$VOLUME_ID/sandboxes/$RESTORED_ID/workspace"
mkdir -p "$WS"
echo seed >"$WS/seed.txt"
chown -R 911:911 "$WS"
host_daemon_sha="$(sha256sum "$FIXTURES/runner-daemon.json" | cut -d' ' -f1)"

# ------------------------------------------------------------- preflights ---
step "negative preflights fail before sysbox-mgr can wipe anything"
mkdir -p "$ROOT/docker/overlay2"
touch "$ROOT/docker/overlay2/sentinel"
expect_preflight_failure() {
  local message="$1"
  shift
  local output status
  set +e
  output="$(timeout 120 docker run --rm --name "$RUNNER-negative" --privileged --cgroupns private "$@" 2>&1)"
  status=$?
  set -e
  ((status != 0)) || fail "preflight unexpectedly passed ($message)"
  grep -qF "$message" <<<"$output" || fail "preflight output lacks '$message': $output"
  echo "ok: $message"
}
expect_preflight_failure "must be a dedicated host bind mount" \
  -v "$ROOT/docker:/var/lib/docker" -v "$ROOT/volumes:/mnt" -e LOCAL_VOLUME_ROOT=/mnt "$IMAGE_TAG"
expect_preflight_failure "same directory as the Docker or volume root" \
  -v "$ROOT/docker:/var/lib/docker" -v "$ROOT/docker:/var/lib/sysbox" -v "$ROOT/volumes:/mnt" -e LOCAL_VOLUME_ROOT=/mnt "$IMAGE_TAG"
expect_preflight_failure "only runs with CONTAINER_RUNTIME=sysbox-runc" \
  -e CONTAINER_RUNTIME= -v "$ROOT/docker:/var/lib/docker" -v "$ROOT/sysbox:/var/lib/sysbox" -v "$ROOT/volumes:/mnt" -e LOCAL_VOLUME_ROOT=/mnt "$IMAGE_TAG"
[[ -f "$ROOT/docker/overlay2/sentinel" ]] || fail "Docker data root was modified by a failed preflight"
rm -rf "$ROOT/docker/overlay2"

# ------------------------------------------------------------ happy path ---
step "start hardened runner"
start_runner
wait_healthy 420
docker logs "$RUNNER" 2>&1 | grep -E 'preflight ok|sysbox-mgr ready|sysbox-fs ready|dockerd ready|sysbox probe ok|daytona-runner started'

step "daemon.json merge preserved mounted settings"
in_runner jq -e '.dns == ["192.168.241.48","192.168.241.49"] and ."insecure-registries" == ["registry:6000"] and .runtimes["sysbox-runc"].path == "/usr/bin/sysbox-runc"' /run/daytona-sysbox/daemon.json >/dev/null ||
  fail "effective daemon.json lost mounted settings"
[[ "$(sha256sum "$FIXTURES/runner-daemon.json" | cut -d' ' -f1)" == "$host_daemon_sha" ]] || fail "mounted daemon.json was modified"
in_runner docker info --format '{{json .RegistryConfig.IndexConfigs}}' | jq -e '."registry:6000".Secure == false' >/dev/null ||
  fail "registry:6000 is not insecure in dockerd"
[[ "$(in_runner docker info --format '{{.DefaultRuntime}}')" == "runc" ]] || fail "default runtime changed"

step "unprivileged Sysbox sandbox with Daytona's HostConfig shape"
storage_args=()
((XFS)) && storage_args=(--storage-opt size=2G)
in_runner docker run -d --name sbx --runtime sysbox-runc --hostname "$SANDBOX_ID" \
  "${storage_args[@]}" --dns 1.1.1.1 --dns 8.8.8.8 -e DOCKER_TLS_CERTDIR= \
  -v "/mnt/daytona-volume-$VOLUME_ID/sandboxes/$SANDBOX_ID/workspace/:/workspace/" \
  -v "/mnt/daytona-volume-$VOLUME_ID/sandboxes/$SANDBOX_ID/workspace/:/config/" \
  "$INNER_DIND_IMAGE" >/dev/null
[[ "$(in_runner docker inspect -f '{{.HostConfig.Runtime}} {{.HostConfig.Privileged}}' sbx)" == "sysbox-runc false" ]] ||
  fail "sandbox HostConfig is not unprivileged sysbox-runc"
read -r inside outside count < <(in_runner docker exec sbx cat /proc/self/uid_map)
[[ "$inside" == 0 && "$outside" == "$SYSBOX_SUBID_BASE" && "$count" == 65536 ]] ||
  fail "unexpected sandbox uid_map: $inside $outside $count"
echo "ok: sandbox uid_map 0 -> $outside ($count)"

step "nested Docker and an inner --privileged container stay inside the user namespace"
deadline=$((SECONDS + 120))
until in_runner docker exec sbx docker version >/dev/null 2>&1; do
  ((SECONDS < deadline)) || fail "nested dockerd did not start in the sandbox"
  sleep 2
done
nested_script='
set -eu
read -r i o c </proc/self/uid_map
[ "$i" = 0 ] && [ "$o" != 0 ] || { echo "inner privileged container is in the host user namespace: $i $o $c"; exit 1; }
if (exec 3>>/proc/sysrq-trigger) 2>/dev/null; then echo "sysrq-trigger openable for write"; exit 1; fi
mkdir -p /tmp/p && mount -t proc proc /tmp/p
if (exec 3>>/tmp/p/sysrq-trigger) 2>/dev/null; then echo "fresh procfs sysrq-trigger openable for write"; exit 1; fi
umount /tmp/p
echo "NESTED OK uid_map=$i:$o:$c"
'
in_runner docker exec sbx docker run --rm --privileged "$INNER_BUSYBOX_IMAGE" sh -c "$nested_script" | grep 'NESTED OK' ||
  fail "inner privileged container escaped Sysbox isolation"

step "workspace ownership stays unshifted (backup/restore contract)"
[[ "$(in_runner docker exec sbx stat -c %u:%g /workspace/seed.txt)" == "911:911" ]] || fail "host 911 file not 911 inside"
in_runner docker exec -u 911:911 sbx sh -c 'echo w >/workspace/from-911 && echo c >/config/from-911-config'
in_runner docker exec sbx sh -c 'echo r >/workspace/from-root'
[[ "$(stat -c %u:%g "$WS/from-911")" == "911:911" ]] || fail "sandbox uid 911 write is $(stat -c %u:%g "$WS/from-911") on host"
[[ "$(stat -c %u:%g "$WS/from-911-config")" == "911:911" ]] || fail "/config write is shifted on host"
[[ "$(stat -c %u:%g "$WS/from-root")" == "0:0" ]] || fail "sandbox root write is $(stat -c %u:%g "$WS/from-root") on host"
shifted="$(find "$WS" \( -uid +$((SYSBOX_SUBID_BASE - 1)) -o -gid +$((SYSBOX_SUBID_BASE - 1)) \) -print)"
[[ -z "$shifted" ]] || fail "host-shifted ownership leaked into workspace: $shifted"
tar --numeric-owner -C "$WS" -cf "$WORK/ws.tar" .
mkdir -p "$RESTORED"
tar --same-owner --numeric-owner -C "$RESTORED" -xf "$WORK/ws.tar"
[[ "$(in_runner docker run --rm --runtime sysbox-runc -v "/mnt/daytona-volume-$VOLUME_ID/sandboxes/$RESTORED_ID/workspace/:/workspace/" "$INNER_BUSYBOX_IMAGE" stat -c %u:%g /workspace/from-911)" == "911:911" ]] ||
  fail "restored workspace is not 911:911 inside a new Sysbox sandbox"
echo "ok: 911:911 round-trips through tar --numeric-owner / --same-owner"

if ((XFS)); then
  step "XFS project quota (StorageOpt.size) is enforced under sysbox-runc"
  if in_runner docker exec sbx sh -c 'dd if=/dev/zero of=/quota-test bs=1M count=2300 2>/dev/null'; then
    fail "2G storage quota not enforced"
  fi
  in_runner docker exec sbx rm -f /quota-test
  echo "ok: write beyond 2G quota rejected"
fi

step "ordered restart keeps nested images (sysbox-mgr syncs before wipe)"
in_runner docker exec sbx docker image inspect "$INNER_BUSYBOX_IMAGE" >/dev/null
docker restart -t 300 "$RUNNER" >/dev/null
wait_healthy 420
in_runner docker start sbx >/dev/null
deadline=$((SECONDS + 120))
until in_runner docker exec sbx docker version >/dev/null 2>&1; do
  ((SECONDS < deadline)) || fail "nested dockerd did not restart"
  sleep 2
done
in_runner docker exec sbx docker image inspect "$INNER_BUSYBOX_IMAGE" >/dev/null ||
  fail "nested image lost across an ordered Runner restart"
echo "ok: nested image survived ordered restart"

step "fail-fast when a Sysbox daemon dies"
in_runner pkill -KILL -x sysbox-fs
deadline=$((SECONDS + 400))
while [[ "$(docker inspect -f '{{.State.Running}}' "$RUNNER")" == "true" ]]; do
  ((SECONDS < deadline)) || fail "runner kept running after sysbox-fs died"
  sleep 2
done
exit_code="$(docker inspect -f '{{.State.ExitCode}}' "$RUNNER")"
((exit_code != 0)) || fail "runner exited 0 after sysbox-fs died"
docker logs "$RUNNER" 2>&1 | grep -F 'critical process sysbox-fs' >/dev/null || fail "supervisor did not report sysbox-fs exit"
echo "ok: runner exited $exit_code after sysbox-fs was killed"

printf '\nSysbox Runner smoke test (xfs=%s): OK\n' "$XFS"
