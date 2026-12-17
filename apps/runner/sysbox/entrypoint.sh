#!/usr/bin/env bash
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# Supervisor for the Sysbox-hardened Daytona Runner. It runs under
# docker-init (tini) as PID 1 and:
#   1. preflights kernel, cgroup v2, user namespaces, FUSE and state dirs;
#   2. starts sysbox-mgr and sysbox-fs and waits for live gRPC endpoints;
#   3. registers sysbox-runc in a copy of the mounted daemon.json without
#      changing insecure-registries, dns or any other key;
#   4. starts dockerd and requires sysbox-runc in `docker info`;
#   5. proves a disposable unprivileged Sysbox container works (userns,
#      SysRq blocked, sysbox-fs procfs, unshifted bind-mount ownership and
#      XFS quota) and only then starts daytona-runner;
#   6. exits non-zero as soon as any critical daemon dies, after stopping the
#      rest in reverse order so Sysbox can sync inner-container state.
set -Eeuo pipefail

# shellcheck source=lib.sh
source /usr/local/lib/daytona-sysbox/lib.sh

SYSBOX_DATA_ROOT="${SYSBOX_DATA_ROOT:-/var/lib/sysbox}"
DOCKER_DATA_ROOT="${DOCKER_DATA_ROOT:-/var/lib/docker}"
LOCAL_VOLUME_ROOT="${LOCAL_VOLUME_ROOT:-/srv/daytona-local-volumes}"
DAEMON_CONFIG_SOURCE="${DAYTONA_SYSBOX_DAEMON_CONFIG:-/etc/docker/daemon.json}"
RUN_DIR="${DAYTONA_SYSBOX_RUN_DIR:-/run/daytona-sysbox}"
LOG_DIR="${DAYTONA_SYSBOX_LOG_DIR:-/var/log/daytona-sysbox}"
SYSBOX_START_TIMEOUT="${SYSBOX_START_TIMEOUT:-60}"
DOCKERD_START_TIMEOUT="${DOCKERD_START_TIMEOUT:-180}"
PROBE_TIMEOUT="${SYSBOX_PROBE_TIMEOUT:-120}"
RUNNER_STOP_TIMEOUT="${RUNNER_STOP_TIMEOUT:-30}"
DOCKERD_STOP_TIMEOUT="${DOCKERD_STOP_TIMEOUT:-120}"
SYSBOX_STOP_TIMEOUT="${SYSBOX_STOP_TIMEOUT:-90}"
PROBE_ROOTFS="/usr/share/daytona-sysbox/probe-rootfs"
PROBE_UID=911
PROBE_GID=911
SANDBOX_BLOCK_RUNNER_INPUT="${SANDBOX_BLOCK_RUNNER_INPUT:-true}"
SANDBOX_EGRESS_DENY="${SANDBOX_EGRESS_DENY:-}"
SANDBOX_BRIDGE_IFACES="${SANDBOX_BRIDGE_IFACES:-br-+ docker0}"
INPUT_GUARD_CHAIN="DAYTONA-INPUT-GUARD"
HOST_GUARD_CHAIN="DAYTONA-HOST-GUARD"

declare -A PIDS=()
STOP_ORDER=(daytona-runner dockerd sysbox-fs sysbox-mgr)
SHUTTING_DOWN=0

# ---------------------------------------------------------------- shutdown ---

stop_component() {
  local name="$1" timeout="$2" pid="${PIDS[$1]:-}"
  [[ -n "$pid" ]] || return 0
  if kill -0 "$pid" 2>/dev/null; then
    log "stopping $name (pid $pid, timeout ${timeout}s)"
    kill -TERM "$pid" 2>/dev/null || true
    local waited=0
    while kill -0 "$pid" 2>/dev/null && ((waited < timeout)); do
      sleep 1
      waited=$((waited + 1))
    done
    if kill -0 "$pid" 2>/dev/null; then
      log "$name did not stop within ${timeout}s; killing"
      kill -KILL "$pid" 2>/dev/null || true
    fi
  fi
  wait "$pid" 2>/dev/null || true
  unset "PIDS[$name]"
}

shutdown_all() {
  ((SHUTTING_DOWN)) && return 0
  SHUTTING_DOWN=1
  local name timeout
  for name in "${STOP_ORDER[@]}"; do
    case "$name" in
      daytona-runner) timeout="$RUNNER_STOP_TIMEOUT" ;;
      dockerd) timeout="$DOCKERD_STOP_TIMEOUT" ;;
      *) timeout="$SYSBOX_STOP_TIMEOUT" ;;
    esac
    stop_component "$name" "$timeout"
  done
  if [[ -n "${LOG_TAIL_PID:-}" ]]; then
    kill "$LOG_TAIL_PID" 2>/dev/null || true
  fi
}

on_signal() {
  log "received $1; shutting down in order: ${STOP_ORDER[*]}"
  shutdown_all
  exit 143
}

on_error() {
  local status=$?
  log "startup failed (exit $status) at line ${BASH_LINENO[0]}: ${BASH_COMMAND}"
  shutdown_all
  exit 1
}

trap 'on_signal SIGTERM' TERM
trap 'on_signal SIGINT' INT
trap on_error ERR

# Override lib.sh's die so startup failures still stop daemons in order.
die() {
  log "FATAL: $*"
  shutdown_all
  exit 1
}

# --------------------------------------------------------------- preflight ---

preflight() {
  local kernel fs_type sysbox_dir docker_dir volume_dir
  [[ "${CONTAINER_RUNTIME:-}" == "$SYSBOX_RUNTIME_NAME" ]] ||
    die "this image only runs with CONTAINER_RUNTIME=$SYSBOX_RUNTIME_NAME (got '${CONTAINER_RUNTIME:-}'); use the standard Runner image for runc"

  kernel="$(uname -r)"
  kernel_at_least "$kernel" "$SYSBOX_MIN_KERNEL" ||
    die "kernel $kernel is older than $SYSBOX_MIN_KERNEL (ID-mapped overlayfs is required)"

  [[ "$(stat -f -c %T /sys/fs/cgroup)" == "cgroup2fs" ]] ||
    die "/sys/fs/cgroup is not cgroup v2"
  [[ -f /sys/fs/cgroup/cgroup.controllers ]] ||
    die "cgroup v2 controllers are not visible; run the Runner with a private cgroup namespace"

  [[ "$(cat /proc/sys/user/max_user_namespaces 2>/dev/null || echo 0)" -gt 0 ]] ||
    die "user namespaces are disabled (user.max_user_namespaces=0)"
  unshare --user --map-root-user true 2>/dev/null ||
    die "cannot create a user namespace"

  [[ -c /dev/fuse ]] || die "/dev/fuse is missing"
  command -v fusermount3 >/dev/null || die "fusermount3 is missing"

  for binary in sysbox-mgr sysbox-fs sysbox-runc; do
    [[ -x "/usr/bin/$binary" ]] || die "/usr/bin/$binary is missing"
  done

  mkdir -p "$SYSBOX_DATA_ROOT"
  mountpoint -q "$SYSBOX_DATA_ROOT" ||
    die "$SYSBOX_DATA_ROOT must be a dedicated host bind mount (sysbox-mgr wipes it on every start)"
  fs_type="$(stat -f -c %T "$SYSBOX_DATA_ROOT")"
  case "$fs_type" in
    overlayfs | tmpfs | shiftfs) die "$SYSBOX_DATA_ROOT is on $fs_type, which Sysbox cannot use" ;;
  esac
  sysbox_dir="$(canonical_dir "$SYSBOX_DATA_ROOT")"
  docker_dir="$(canonical_dir "$DOCKER_DATA_ROOT" || true)"
  volume_dir="$(canonical_dir "$LOCAL_VOLUME_ROOT" || true)"
  [[ -n "$docker_dir" ]] || die "$DOCKER_DATA_ROOT does not exist"
  [[ -n "$volume_dir" ]] || die "LOCAL_VOLUME_ROOT $LOCAL_VOLUME_ROOT does not exist"
  for other in "$docker_dir" "$volume_dir"; do
    paths_overlap "$sysbox_dir" "$other" &&
      die "$SYSBOX_DATA_ROOT overlaps $other; sysbox-mgr would delete it"
  done
  if [[ "$(stat -c %d:%i "$sysbox_dir")" == "$(stat -c %d:%i "$docker_dir")" ||
    "$(stat -c %d:%i "$sysbox_dir")" == "$(stat -c %d:%i "$volume_dir")" ]]; then
    die "$SYSBOX_DATA_ROOT is the same directory as the Docker or volume root"
  fi
  looks_like_docker_root "$sysbox_dir" &&
    die "$SYSBOX_DATA_ROOT contains a Docker data root; refusing to let sysbox-mgr wipe it"
  contains_daytona_volumes "$sysbox_dir" &&
    die "$SYSBOX_DATA_ROOT contains Daytona volumes; refusing to let sysbox-mgr wipe it"

  [[ "$SANDBOX_BLOCK_RUNNER_INPUT" == "true" || "$SANDBOX_BLOCK_RUNNER_INPUT" == "false" ]] ||
    die "SANDBOX_BLOCK_RUNNER_INPUT must be 'true' or 'false' (got '$SANDBOX_BLOCK_RUNNER_INPUT')"
  validate_sandbox_egress_deny

  log "preflight ok: kernel=$kernel cgroup=v2 sysbox-data-root=$sysbox_dir ($fs_type) docker-root=$docker_dir volumes=$volume_dir"
}

# ------------------------------------------------------------- components ---

wait_for() {
  local description="$1" timeout="$2" pid="$3"
  shift 3
  local waited=0
  until "$@" >/dev/null 2>&1; do
    kill -0 "$pid" 2>/dev/null || die "$description: process exited during startup"
    ((waited < timeout)) || die "$description: not ready after ${timeout}s"
    sleep 1
    waited=$((waited + 1))
  done
}

start_sysbox() {
  mkdir -p "$LOG_DIR" "$RUN_DIR"
  : >"$LOG_DIR/sysbox-mgr.log"
  : >"$LOG_DIR/sysbox-fs.log"
  # Stream daemon logs to the container log; not a critical process.
  tail -n +1 -F "$LOG_DIR/sysbox-mgr.log" "$LOG_DIR/sysbox-fs.log" 2>/dev/null &
  LOG_TAIL_PID=$!

  /usr/bin/sysbox-mgr \
    --log "$LOG_DIR/sysbox-mgr.log" \
    --data-root "$SYSBOX_DATA_ROOT" \
    --fsuid-map-fail-on-error &
  PIDS[sysbox-mgr]=$!
  wait_for "sysbox-mgr" "$SYSBOX_START_TIMEOUT" "${PIDS[sysbox-mgr]}" grpc_socket_alive "$SYSBOX_MGR_SOCKET"
  sysbox_mgr_capabilities_ok "$LOG_DIR/sysbox-mgr.log" ||
    die "sysbox-mgr did not verify ID-mapped mounts and overlayfs-on-ID-mapped-mounts on $SYSBOX_DATA_ROOT; see $LOG_DIR/sysbox-mgr.log"
  log "sysbox-mgr ready (pid ${PIDS[sysbox-mgr]})"

  /usr/bin/sysbox-fs --log "$LOG_DIR/sysbox-fs.log" &
  PIDS[sysbox-fs]=$!
  wait_for "sysbox-fs" "$SYSBOX_START_TIMEOUT" "${PIDS[sysbox-fs]}" grpc_socket_alive "$SYSBOX_FS_SOCKET"
  log "sysbox-fs ready (pid ${PIDS[sysbox-fs]})"
}

start_dockerd() {
  local effective="$RUN_DIR/daemon.json" runtimes
  merge_daemon_config "$DAEMON_CONFIG_SOURCE" "$effective" ||
    die "cannot register $SYSBOX_RUNTIME_NAME in $DAEMON_CONFIG_SOURCE"
  log "dockerd config: $(jq -c 'del(.runtimes) | keys' "$effective") + runtimes $(jq -c '.runtimes | keys' "$effective")"

  # hack/dind (from the pinned docker:dind image) mounts securityfs, moves
  # processes into /init so cgroup v2 controllers can be delegated, makes /
  # rshared and execs dockerd.
  dind dockerd --config-file "$effective" --host=unix:///var/run/docker.sock &
  PIDS[dockerd]=$!
  wait_for "dockerd" "$DOCKERD_START_TIMEOUT" "${PIDS[dockerd]}" docker version
  runtimes="$(docker info --format '{{json .Runtimes}}')"
  runtime_registered "$runtimes" ||
    die "dockerd does not report $SYSBOX_RUNTIME_NAME at $SYSBOX_RUNTIME_PATH: $runtimes"
  [[ "$(docker info --format '{{.DefaultRuntime}}')" == "runc" ]] ||
    die "dockerd default runtime changed; legacy containers must keep runc"
  log "dockerd ready (pid ${PIDS[dockerd]}); runtimes: $(jq -c 'keys' <<<"$runtimes")"
}

# The probe image is imported from a static busybox rootfs baked into this
# image, so the readiness probe never needs a registry.
ensure_probe_image() {
  PROBE_IMAGE="daytona-sysbox-probe:$(cat /usr/share/daytona-sysbox/probe-image-id)"
  if ! docker image inspect "$PROBE_IMAGE" >/dev/null 2>&1; then
    tar -C "$PROBE_ROOTFS" -c . | docker import --change 'CMD ["/bin/sh"]' - "$PROBE_IMAGE" >/dev/null
  fi
}

run_sysbox_probe() {
  local name="daytona-sysbox-probe-$$" probe_dir="$LOCAL_VOLUME_ROOT/.daytona-sysbox-probe-$$" backing quota_args=() inspect owner want stale
  ensure_probe_image

  # Remove leftovers from an interrupted earlier probe before starting.
  stale="$(docker ps -aq --filter label=daytona.sysbox-probe=true)"
  if [[ -n "$stale" ]]; then
    # shellcheck disable=SC2086
    docker rm -f $stale >/dev/null
  fi
  rm -rf "$LOCAL_VOLUME_ROOT"/.daytona-sysbox-probe-*

  # Ownership contract: host 911:911 must appear as 911:911 inside and files
  # written in the sandbox must land unshifted on the host volume filesystem.
  rm -rf "$probe_dir"
  mkdir -m 0770 "$probe_dir"
  chown "$PROBE_UID:$PROBE_GID" "$probe_dir"

  backing="$(docker info --format '{{range .DriverStatus}}{{if eq (index . 0) "Backing Filesystem"}}{{index . 1}}{{end}}{{end}}')"
  if [[ "$backing" == "xfs" && "${RESOURCE_LIMITS_DISABLED:-false}" != "true" ]]; then
    quota_args=(--storage-opt size=64M)
  fi

  cleanup_probe() {
    docker rm -f "$name" >/dev/null 2>&1 || true
    rm -rf "$probe_dir"
  }

  if ! docker create --name "$name" --runtime "$SYSBOX_RUNTIME_NAME" --network none \
    --label daytona.sysbox-probe=true "${quota_args[@]}" \
    -e "PROBE_UID=$PROBE_UID" -e "PROBE_GID=$PROBE_GID" -e "PROBE_QUOTA=${#quota_args[@]}" \
    -v "$probe_dir:/probe" "$PROBE_IMAGE" /bin/sh /probe.sh >/dev/null; then
    cleanup_probe
    die "cannot create a $SYSBOX_RUNTIME_NAME probe container (storage-opt: ${quota_args[*]:-none})"
  fi

  inspect="$(docker inspect --format '{{.HostConfig.Runtime}} {{.HostConfig.Privileged}}' "$name")"
  if [[ "$inspect" != "$SYSBOX_RUNTIME_NAME false" ]]; then
    cleanup_probe
    die "probe container HostConfig is '$inspect', want '$SYSBOX_RUNTIME_NAME false'"
  fi

  if ! timeout "$PROBE_TIMEOUT" docker start --attach "$name"; then
    docker logs "$name" 2>&1 | tail -n 20 >&2 || true
    cleanup_probe
    die "Sysbox probe container failed"
  fi

  for file in root-created chowned-911; do
    owner="$(stat -c %u:%g "$probe_dir/$file" 2>/dev/null || echo missing)"
    case "$file" in
      root-created) want="0:0" ;;
      chowned-911) want="$PROBE_UID:$PROBE_GID" ;;
    esac
    if [[ "$owner" != "$want" ]]; then
      cleanup_probe
      die "bind-mount ownership is shifted: $file is $owner on the host, want $want"
    fi
  done
  cleanup_probe
  log "sysbox probe ok: userns, SysRq blocked, sysbox-fs procfs, unshifted ownership on $LOCAL_VOLUME_ROOT, quota=${quota_args[*]:-n/a}"
}

validate_sandbox_egress_deny() {
  [[ -n "$SANDBOX_EGRESS_DENY" ]] || return 0
  [[ "$SANDBOX_EGRESS_DENY" != *, && "$SANDBOX_EGRESS_DENY" != ,* ]] ||
    die "SANDBOX_EGRESS_DENY contains an empty entry: '$SANDBOX_EGRESS_DENY'"
  local raw
  local -a entries
  IFS=',' read -r -a entries <<<"$SANDBOX_EGRESS_DENY"
  for raw in "${entries[@]}"; do
    parse_egress_deny_entry "$raw" >/dev/null ||
      die "invalid SANDBOX_EGRESS_DENY entry '$raw' (expected IPv4[/CIDR][:all|:port|:tcp:port|:udp:port])"
  done
}

# apply_sandbox_network_guard installs idempotent iptables guard chains inside
# the Runner's network namespace. It uses a targeted denylist (not a blanket
# intranet block) so sandboxes keep reaching internal model/KB/MCP services
# while blocking Runner control ports and sensitive infrastructure endpoints.
# The Runner's own outbound traffic (e.g. pulling from registry:6000) does not
# enter via the sandbox bridges and stays unaffected.
apply_sandbox_network_guard() {
  local -a bridges entries
  local br raw dest proto port return_line deny_count=0
  read -r -a bridges <<<"$SANDBOX_BRIDGE_IFACES"
  ((${#bridges[@]} > 0)) || die "SANDBOX_BRIDGE_IFACES cannot be empty"

  iptables -N "$INPUT_GUARD_CHAIN" 2>/dev/null || true
  iptables -F "$INPUT_GUARD_CHAIN"
  if [[ "$SANDBOX_BLOCK_RUNNER_INPUT" == "true" ]]; then
    for br in "${bridges[@]}"; do
      iptables -A "$INPUT_GUARD_CHAIN" -i "$br" -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
      iptables -A "$INPUT_GUARD_CHAIN" -i "$br" -p udp --dport 53 -j RETURN
      iptables -A "$INPUT_GUARD_CHAIN" -i "$br" -p tcp --dport 53 -j RETURN
      iptables -A "$INPUT_GUARD_CHAIN" -i "$br" -j DROP
    done
  fi
  iptables -A "$INPUT_GUARD_CHAIN" -j RETURN
  while iptables -D INPUT -j "$INPUT_GUARD_CHAIN" 2>/dev/null; do :; done
  iptables -I INPUT 1 -j "$INPUT_GUARD_CHAIN"

  iptables -N DOCKER-USER 2>/dev/null || true
  iptables -N "$HOST_GUARD_CHAIN" 2>/dev/null || true
  iptables -F "$HOST_GUARD_CHAIN"
  iptables -A "$HOST_GUARD_CHAIN" -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
  if [[ -n "$SANDBOX_EGRESS_DENY" ]]; then
    IFS=',' read -r -a entries <<<"$SANDBOX_EGRESS_DENY"
    for raw in "${entries[@]}"; do
      read -r dest proto port <<<"$(parse_egress_deny_entry "$raw")"
      deny_count=$((deny_count + 1))
      for br in "${bridges[@]}"; do
        case "$proto" in
          all)
            iptables -A "$HOST_GUARD_CHAIN" -i "$br" -d "$dest" -j DROP
            ;;
          both)
            iptables -A "$HOST_GUARD_CHAIN" -i "$br" -d "$dest" -p tcp --dport "$port" -j DROP
            iptables -A "$HOST_GUARD_CHAIN" -i "$br" -d "$dest" -p udp --dport "$port" -j DROP
            ;;
          tcp | udp)
            iptables -A "$HOST_GUARD_CHAIN" -i "$br" -d "$dest" -p "$proto" --dport "$port" -j DROP
            ;;
        esac
      done
    done
  fi
  iptables -A "$HOST_GUARD_CHAIN" -j RETURN
  while iptables -D DOCKER-USER -j "$HOST_GUARD_CHAIN" 2>/dev/null; do :; done
  return_line="$(iptables -L DOCKER-USER --line-numbers -n | awk '$2 == "RETURN" {print $1; exit}')"
  if [[ -n "$return_line" ]]; then
    iptables -I DOCKER-USER "$return_line" -j "$HOST_GUARD_CHAIN"
  else
    iptables -A DOCKER-USER -j "$HOST_GUARD_CHAIN"
  fi

  if [[ -d /etc/iptables && -w /etc/iptables ]]; then
    iptables-save >/etc/iptables/rules.v4 2>/dev/null || true
  fi
  log "sandbox network guard ok: block_runner_input=$SANDBOX_BLOCK_RUNNER_INPUT deny_entries=$deny_count bridges=(${bridges[*]})"
}

start_runner() {
  daytona-runner &
  PIDS[daytona-runner]=$!
  log "daytona-runner started (pid ${PIDS[daytona-runner]})"
}

# -------------------------------------------------------------- supervise ---

supervise() {
  local exited_pid status name=unknown candidate
  trap - ERR
  set +e
  wait -n -p exited_pid "${PIDS[@]}"
  status=$?
  set -e
  for candidate in "${!PIDS[@]}"; do
    if [[ "${PIDS[$candidate]}" == "$exited_pid" ]]; then
      name="$candidate"
      unset "PIDS[$candidate]"
    fi
  done
  log "critical process $name (pid ${exited_pid:-?}) exited with status $status; stopping the Runner"
  shutdown_all
  exit 1
}

main() {
  preflight
  # Delegate cgroup v2 controllers before any daemon starts (idempotent).
  dind true
  start_sysbox
  start_dockerd
  apply_sandbox_network_guard
  run_sysbox_probe
  start_runner
  supervise
}

main "$@"
