#!/usr/bin/env bash
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# Read-only office02 host preflight for the Sysbox pilot (ruiinsurance/daytona#29).
# Run as root on office02 BEFORE switching images. It never restarts, writes
# or reconfigures anything, and prints no environment values or secrets.
#
#   sudo ./preflight-host.sh [--idmap-probe]
#
# --idmap-probe additionally performs a temporary ID-mapped bind mount of a
#   scratch directory under the Sysbox data-root parent and removes it again.
set -Euo pipefail
# Checks intentionally use `test && pass || failc`; pass never fails.
# shellcheck disable=SC2015

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=office02-lib.sh
source "$SCRIPT_DIR/office02-lib.sh"

IDMAP_PROBE=0
[[ "${1:-}" == "--idmap-probe" ]] && IDMAP_PROBE=1
MIN_SYSBOX_FREE_GB="${MIN_SYSBOX_FREE_GB:-50}"

require_office02

echo "== host"
kernel="$(uname -r)"
info "kernel $kernel, $(. /etc/os-release && echo "$PRETTY_NAME"), arch $(uname -m)"
[[ "$(uname -m)" == "x86_64" ]] && pass "arch x86_64" || failc "arch $(uname -m) is not x86_64"
if [[ "$kernel" =~ ^([0-9]+)\.([0-9]+) ]] && ((BASH_REMATCH[1] > 5 || (BASH_REMATCH[1] == 5 && BASH_REMATCH[2] >= 19))); then
  pass "kernel >= 5.19 (ID-mapped overlayfs)"
else
  failc "kernel $kernel < 5.19"
fi
[[ "$kernel" == "6.12.0-264.16.1.el10_3.x86_64" ]] && pass "kernel matches the pilot baseline" ||
  warn "kernel differs from the recorded baseline 6.12.0-264.16.1.el10_3.x86_64; re-run the pilot matrix"
[[ "$(stat -f -c %T /sys/fs/cgroup)" == "cgroup2fs" ]] && pass "cgroup v2" || failc "not cgroup v2"
userns="$(cat /proc/sys/user/max_user_namespaces 2>/dev/null || echo 0)"
((userns > 0)) && pass "user.max_user_namespaces=$userns" || failc "user namespaces disabled"
unshare --user --map-root-user true 2>/dev/null && pass "user namespace creation works" || failc "cannot create a user namespace"
[[ -c /dev/fuse ]] && pass "/dev/fuse present" || failc "/dev/fuse missing"
selinux="$(getenforce 2>/dev/null || echo Disabled)"
[[ "$selinux" != "Enforcing" ]] && pass "SELinux $selinux" || failc "SELinux Enforcing is unproven with Sysbox-in-Docker"
sysrq="$(cat /proc/sys/kernel/sysrq)"
info "kernel.sysrq=$sysrq (does not block /proc/sysrq-trigger writes; Sysbox userns does)"
# Sysbox scaling sysctls (managed by /etc/sysctl.d/99-suna-sysbox.conf on office02).
for pair in kernel.keys.maxkeys:20000 kernel.keys.maxbytes:400000 fs.inotify.max_user_instances:16384 fs.inotify.max_user_watches:1048576; do
  key="${pair%%:*}" min="${pair##*:}"
  value="$(sysctl -n "$key" 2>/dev/null || echo 0)"
  ((value >= min)) && pass "$key=$value" || warn "$key=$value (< $min; raise via /etc/sysctl.d/99-suna-sysbox.conf)"
done
# Sandbox root maps to host 165536-231071 (image-pinned); host-side subordinate
# ranges overlapping it would make audit ownership ambiguous.
if awk -F: -v lo="$SYSBOX_SUBID_BASE" -v hi=$((SYSBOX_SUBID_BASE + 65536)) \
  'NF == 3 && $2 < hi && $2 + $3 > lo { found = 1 } END { exit !found }' /etc/subuid /etc/subgid 2>/dev/null; then
  warn "host /etc/subuid or /etc/subgid overlaps the Sysbox range $SYSBOX_SUBID_BASE-$((SYSBOX_SUBID_BASE + 65535))"
else
  pass "no host subordinate ID range overlaps $SYSBOX_SUBID_BASE-$((SYSBOX_SUBID_BASE + 65535))"
fi

echo "== storage"
app_fs="$(findmnt -no FSTYPE --target /app)"
app_opts="$(findmnt -no OPTIONS --target /app)"
[[ "$app_fs" == "xfs" ]] && pass "/app is XFS" || failc "/app is $app_fs, expected xfs"
grep -Eq '(^|,)(prjquota|pquota)(,|$)' <<<"$app_opts" && pass "/app has project quota ($app_opts)" ||
  failc "/app lacks prjquota/pquota; StorageOpt.size would fail"
if command -v xfs_info >/dev/null; then
  xfs_info /app 2>/dev/null | grep -q 'ftype=1' && pass "/app XFS ftype=1" || failc "/app XFS ftype is not 1 (overlayfs needs d_type)"
else
  warn "xfs_info not installed; cannot confirm ftype=1"
fi

echo "== runner container $RUNNER_CONTAINER"
if ! docker inspect "$RUNNER_CONTAINER" >/dev/null 2>&1; then
  failc "container $RUNNER_CONTAINER not found"
  finish
fi
info "image $(docker inspect -f '{{.Config.Image}}' "$RUNNER_CONTAINER") ($(docker inspect -f '{{.Image}}' "$RUNNER_CONTAINER"))"
docker version --format '{{.Server.Version}}' | grep -qx '28.5.2' && pass "outer Docker 28.5.2" ||
  warn "outer Docker is $(docker version --format '{{.Server.Version}}')"
compose_version="$(docker compose version --short 2>/dev/null || echo 0)"
[[ "$(printf '%s\n2.15.0\n' "$compose_version" | sort -V | head -1)" == "2.15.0" ]] &&
  pass "Compose $compose_version supports cgroup: private" || failc "Compose $compose_version < 2.15 (no cgroup key)"
[[ "$(docker inspect -f '{{.HostConfig.Privileged}}' "$RUNNER_CONTAINER")" == "true" ]] &&
  pass "outer runner is privileged (required for Sysbox-in-Docker)" || failc "outer runner is not privileged"
info "outer runner cgroupns: $(docker inspect -f '{{.HostConfig.CgroupnsMode}}' "$RUNNER_CONTAINER") (pilot sets private)"
networks="$(docker inspect -f '{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}' "$RUNNER_CONTAINER")"
bridge_ok=0
for net in $networks; do
  br_name="$(docker network inspect -f '{{index .Options "com.docker.network.bridge.name"}}' "$net" 2>/dev/null || true)"
  if [[ "$net" == "br-daytona" || "$br_name" == "br-daytona" ]]; then
    bridge_ok=1
    pass "attached to bridge network $net (iface=${br_name:-$net})"
    break
  fi
done
((bridge_ok)) || warn "networks: $networks"

docker_root="$(runner_mount_source /var/lib/docker)"
volume_target="$VOLUME_MOUNT_TARGET"
volume_root="$(runner_mount_source "$volume_target")"
if [[ -z "$volume_root" && "$volume_target" != "/mnt" ]]; then
  volume_target="/mnt"
  volume_root="$(runner_mount_source /mnt)"
fi
daemon_json="$(runner_mount_source /etc/docker/daemon.json)"
[[ -n "$docker_root" ]] && pass "Docker root $docker_root" || failc "/var/lib/docker is not a bind mount"
[[ -n "$volume_root" ]] && pass "volume root $volume_root -> $volume_target" || failc "$volume_target is not a bind mount"
propagation="$(docker inspect -f "{{range .Mounts}}{{if eq .Destination \"$volume_target\"}}{{.Propagation}}{{end}}{{end}}" "$RUNNER_CONTAINER")"
[[ "$propagation" == "rshared" ]] && pass "$volume_target propagation rshared" || warn "$volume_target propagation is '$propagation'"
local_root="$(docker exec "$RUNNER_CONTAINER" printenv LOCAL_VOLUME_ROOT 2>/dev/null || true)"
[[ "$local_root" == "$volume_target" ]] && pass "LOCAL_VOLUME_ROOT=$local_root" || warn "LOCAL_VOLUME_ROOT='$local_root' (expected $volume_target)"
if [[ -n "$daemon_json" ]]; then
  pass "daemon.json mounted from $daemon_json"
  if jq -e '."insecure-registries" | index("registry:6000")' "$daemon_json" >/dev/null 2>&1; then
    pass "insecure-registries contains registry:6000"
  else
    failc "insecure-registries lacks registry:6000"
  fi
  info "dns: $(jq -c '.dns // []' "$daemon_json")"
  jq -e 'has("userns-remap") or has("default-runtime") or ((.runtimes // {}) | has("sysbox-runc"))' "$daemon_json" >/dev/null 2>&1 &&
    failc "daemon.json sets userns-remap/default-runtime/sysbox-runc; supervisor would refuse it" ||
    pass "daemon.json is compatible with the runtime merge"
else
  warn "no mounted /etc/docker/daemon.json; image default {insecure-registries: [registry:6000]} applies"
fi

echo "== inner Docker inventory (read-only)"
if docker exec "$RUNNER_CONTAINER" docker info >/dev/null 2>&1; then
  total="$(docker exec "$RUNNER_CONTAINER" docker ps -aq | wc -l)"
  legacy="$(docker exec "$RUNNER_CONTAINER" sh -c 'ids=$(docker ps -aq); [ -z "$ids" ] || docker inspect -f "{{.Name}} {{.HostConfig.Runtime}} {{.HostConfig.Privileged}}" $ids' | awk '$2 != "sysbox-runc" || $3 == "true"' | wc -l)"
  info "inner containers: $total"
  ((legacy == 0)) && pass "no legacy runc/privileged sandboxes (pilot requires an empty runner)" ||
    failc "$legacy legacy runc/privileged container(s) exist; evacuate them before the pilot"
  info "inner storage: $(docker exec "$RUNNER_CONTAINER" docker info --format '{{.Driver}} on {{range .DriverStatus}}{{if eq (index . 0) "Backing Filesystem"}}{{index . 1}}{{end}}{{end}}')"
else
  warn "inner dockerd not reachable through $RUNNER_CONTAINER"
fi

echo "== Sysbox data root $SYSBOX_HOST_DIR"
for other in "$docker_root" "$volume_root" /app /app/suna-production; do
  [[ -n "$other" ]] || continue
  case "$SYSBOX_HOST_DIR/" in
    "${other%/}/") failc "Sysbox data root equals $other" ;;
  esac
  case "${other%/}/" in
    "$SYSBOX_HOST_DIR/"*) failc "Sysbox data root contains $other (sysbox-mgr would delete it)" ;;
  esac
done
if [[ -e "$SYSBOX_HOST_DIR" ]]; then
  if [[ -n "$(ls -A "$SYSBOX_HOST_DIR" 2>/dev/null)" ]]; then
    for marker in overlay2 containers image; do
      [[ -e "$SYSBOX_HOST_DIR/$marker" ]] && failc "$SYSBOX_HOST_DIR contains '$marker' (looks like a Docker root)"
    done
    compgen -G "$SYSBOX_HOST_DIR/daytona-volume-*" >/dev/null && failc "$SYSBOX_HOST_DIR contains Daytona volumes"
    warn "$SYSBOX_HOST_DIR is not empty (expected only if a previous pilot ran)"
  else
    pass "$SYSBOX_HOST_DIR exists and is empty"
  fi
else
  info "$SYSBOX_HOST_DIR does not exist yet (create with: install -d -m 0710 -o root -g root $SYSBOX_HOST_DIR)"
fi
parent="$(dirname "$SYSBOX_HOST_DIR")"
parent_fs="$(findmnt -no FSTYPE --target "$parent")"
[[ "$parent_fs" == "xfs" || "$parent_fs" == "ext4" || "$parent_fs" == "btrfs" ]] &&
  pass "Sysbox data root filesystem: $parent_fs" || failc "Sysbox data root filesystem $parent_fs is unsupported"
free_gb="$(df -BG --output=avail "$parent" | tail -1 | tr -dc 0-9)"
((free_gb >= MIN_SYSBOX_FREE_GB)) && pass "${free_gb}G free for nested Docker data" ||
  failc "only ${free_gb}G free under $parent (< ${MIN_SYSBOX_FREE_GB}G)"

if ((IDMAP_PROBE)); then
  echo "== ID-mapped bind mount probe on $parent_fs"
  scratch="$(mktemp -d "$parent/.sysbox-idmap-probe.XXXXXX")"
  mkdir "$scratch/src" "$scratch/dst"
  chown 911:911 "$scratch/src"
  # util-linux syntax: <type>:<id on disk>:<id seen in the mount>:<count>.
  mapped=$((SYSBOX_SUBID_BASE + 911))
  if mount --bind -o "X-mount.idmap=b:0:${SYSBOX_SUBID_BASE}:65536" "$scratch/src" "$scratch/dst" 2>/dev/null; then
    owner="$(stat -c %u:%g "$scratch/dst")"
    umount "$scratch/dst"
    [[ "$owner" == "$mapped:$mapped" ]] &&
      pass "ID-mapped bind mounts work on $parent_fs" || failc "ID-mapped mount shows $owner"
  else
    failc "ID-mapped bind mount failed on $parent_fs (util-linux >= 2.39 needed for X-mount.idmap)"
  fi
  rm -rf "$scratch"
fi

echo "== backup / restore workers"
for worker in workspace-backup-worker workspace-restore-worker; do
  if docker inspect "$worker" >/dev/null 2>&1; then
    info "$worker: $(docker inspect -f '{{.State.Status}} network={{.HostConfig.NetworkMode}}' "$worker")"
  else
    warn "$worker container not found"
  fi
done
if [[ -n "$volume_root" ]]; then
  shifted="$(find "$volume_root" -xdev -maxdepth 6 \( -uid +$((SYSBOX_SUBID_BASE - 1)) -o -gid +$((SYSBOX_SUBID_BASE - 1)) \) -print -quit 2>/dev/null)"
  [[ -z "$shifted" ]] && pass "no host-shifted (>= $SYSBOX_SUBID_BASE) ownership under $volume_root" ||
    failc "host-shifted ownership already present: $shifted"
fi

finish
