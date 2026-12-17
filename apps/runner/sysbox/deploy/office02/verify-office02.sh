#!/usr/bin/env bash
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# office02 Sysbox pilot verification matrix (ruiinsurance/daytona#29).
# Run as root on office02 after the hardened Runner is up. Non-destructive:
# SysRq is only opened for append (never written), probe files are removed,
# and no secret is printed (the Runner token is used inside the container
# and only selected JSON fields are shown).
#
#   sudo ./verify-office02.sh                          # Runner-level checks
#   sudo ./verify-office02.sh --sandbox <sandbox-id>   # + canary sandbox matrix
#   sudo ./verify-office02.sh --compare <orig-dir> <restored-dir>
#                                                      # backup/restore ownership diff
#
# Optional environment for the sandbox matrix:
#   DNS_TARGETS="registry.intranet www.qq.com"   names resolved inside the sandbox
#   HTTPS_TARGETS="https://www.qq.com"           URLs fetched inside the sandbox
#   PROXY_OPENCODE_URL="http://<prod01>:4000/..." OpenCode :8000 via the prod01 proxy
set -Euo pipefail
# Checks intentionally use `test && pass || failc`; pass never fails.
# shellcheck disable=SC2015

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=office02-lib.sh
source "$SCRIPT_DIR/office02-lib.sh"

SANDBOX=""
COMPARE_ORIG=""
COMPARE_RESTORED=""
case "${1:-}" in
  --sandbox) SANDBOX="${2:?sandbox id required}" ;;
  --compare)
    COMPARE_ORIG="${2:?original dir required}"
    COMPARE_RESTORED="${3:?restored dir required}"
    ;;
  "") ;;
  *)
    echo "usage: $0 [--sandbox <id> | --compare <orig> <restored>]" >&2
    exit 2
    ;;
esac

require_office02

ownership_manifest() {
  (cd "$1" && find . -xdev -printf '%U:%G %m %y %p\n' | LC_ALL=C sort)
}

if [[ -n "$COMPARE_ORIG" ]]; then
  echo "== backup/restore ownership round trip"
  diff <(ownership_manifest "$COMPARE_ORIG") <(ownership_manifest "$COMPARE_RESTORED") >/dev/null &&
    pass "uid:gid, mode and type identical for every path" ||
    failc "ownership/mode differ between $COMPARE_ORIG and $COMPARE_RESTORED (diff the manifests)"
  shifted="$(find "$COMPARE_RESTORED" -xdev \( -uid +$((SYSBOX_SUBID_BASE - 1)) -o -gid +$((SYSBOX_SUBID_BASE - 1)) \) -print -quit)"
  [[ -z "$shifted" ]] && pass "no host-shifted IDs in restored workspace" || failc "shifted ID in restore: $shifted"
  finish
fi

in_runner() { docker exec "$RUNNER_CONTAINER" "$@"; }

echo "== 1. runner $RUNNER_CONTAINER"
[[ "$(docker inspect -f '{{.State.Health.Status}}' "$RUNNER_CONTAINER" 2>/dev/null)" == "healthy" ]] &&
  pass "container healthy" || failc "container not healthy"
info "image $(docker inspect -f '{{.Config.Image}}' "$RUNNER_CONTAINER")"
[[ "$(docker inspect -f '{{.HostConfig.CgroupnsMode}}' "$RUNNER_CONTAINER")" == "private" ]] &&
  pass "private cgroup namespace" || failc "outer runner cgroupns is not private"
[[ "$(runner_mount_source /var/lib/sysbox)" == "$SYSBOX_HOST_DIR" ]] &&
  pass "/var/lib/sysbox <- $SYSBOX_HOST_DIR" || failc "/var/lib/sysbox is not bound from $SYSBOX_HOST_DIR"
code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 "http://$OFFICE02_IP:3003/" || true)"
[[ "$code" == 2* ]] && pass "Runner API http://$OFFICE02_IP:3003/ -> $code" || failc "Runner API returned '$code'"
# Avoid `grep -q` with `set -o pipefail`: once container logs exceed one pipe
# buffer, `grep -q` exits early and causes `docker logs` to exit with SIGPIPE (141).
docker logs "$RUNNER_CONTAINER" 2>&1 | grep -F 'sysbox probe ok' >/dev/null && pass "startup Sysbox probe passed" ||
  failc "no 'sysbox probe ok' in runner logs"
in_runner printenv CONTAINER_RUNTIME | grep -qx sysbox-runc && pass "CONTAINER_RUNTIME=sysbox-runc" ||
  failc "CONTAINER_RUNTIME is not sysbox-runc"
[[ "$(docker inspect -f '{{index .Config.Labels "io.suna.runner.hardening"}}' "$RUNNER_CONTAINER")" == "sysbox-runc" ]] &&
  pass "label io.suna.runner.hardening=sysbox-runc" || failc "hardening label missing"
# shellcheck disable=SC2016 # expanded inside the Runner container
service_health="$(in_runner sh -c 'curl -fsS --max-time 10 -H "Authorization: Bearer ${DAYTONA_RUNNER_TOKEN:-$API_TOKEN}" "http://127.0.0.1:${API_PORT:-3003}/info"' 2>/dev/null |
  jq -c '[.serviceHealth[]? | {serviceName, healthy}]' 2>/dev/null || true)"
jq -e 'map(select(.serviceName == "sysbox-mgr" or .serviceName == "sysbox-fs" or .serviceName == "sysbox-runc") | select(.healthy)) | length == 3' \
  <<<"${service_health:-[]}" >/dev/null && pass "GET /info serviceHealth: $service_health" ||
  failc "GET /info serviceHealth lacks healthy sysbox-mgr/sysbox-fs/sysbox-runc: ${service_health:-unavailable}"
version="$(curl -fsS --max-time 5 "http://$OFFICE02_IP:3003/" 2>/dev/null | jq -r '.version // empty' 2>/dev/null || true)"
[[ "$version" == *sysbox* ]] && pass "appVersion $version" || warn "appVersion '$version' does not carry the sysbox marker"
in_runner docker info --format '{{json .Runtimes}}' | jq -e '."sysbox-runc".path == "/usr/bin/sysbox-runc"' >/dev/null &&
  pass "inner dockerd reports sysbox-runc" || failc "inner dockerd lacks sysbox-runc"
in_runner jq -e '."insecure-registries" | index("registry:6000")' /run/daytona-sysbox/daemon.json >/dev/null &&
  pass "insecure-registries preserved: $(in_runner jq -c '."insecure-registries"' /run/daytona-sysbox/daemon.json)" ||
  failc "insecure-registries lost"
info "dns preserved: $(in_runner jq -c '.dns // []' /run/daytona-sysbox/daemon.json)"
# shellcheck disable=SC2016 # expanded inside the Runner container
me="$(in_runner sh -c 'curl -fsS --max-time 10 -H "Authorization: Bearer ${DAYTONA_RUNNER_TOKEN:-$API_TOKEN}" "${DAYTONA_API_URL:-$SERVER_URL}/runners/me"' 2>/dev/null |
  jq -c '{id, name, state, unschedulable}' 2>/dev/null || true)"
if [[ -n "$me" ]]; then
  [[ "$(jq -r .state <<<"$me")" == "ready" ]] && pass "daytona-api runner state ready: $me" || failc "daytona-api runner: $me"
  [[ "$(jq -r .unschedulable <<<"$me")" == "true" ]] && pass "runner stays unschedulable during the pilot" ||
    warn "runner is schedulable; the pilot expects unschedulable=true"
else
  failc "could not read /runners/me from daytona-api"
fi

if [[ -z "$SANDBOX" ]]; then
  finish
fi

echo "== 2. canary sandbox $SANDBOX configuration"
fmt='{{.HostConfig.Runtime}} {{.HostConfig.Privileged}} pid={{.HostConfig.PidMode}} net={{.HostConfig.NetworkMode}} ipc={{.HostConfig.IpcMode}} uts={{.HostConfig.UTSMode}} userns={{.HostConfig.UsernsMode}} cgroupns={{.HostConfig.CgroupnsMode}} devices={{len .HostConfig.Devices}}'
cfg="$(in_runner docker inspect -f "$fmt" "$SANDBOX" 2>/dev/null || true)"
info "$cfg"
[[ "$cfg" == "sysbox-runc false "* ]] && pass "Runtime=sysbox-runc Privileged=false" || failc "sandbox is not unprivileged sysbox-runc"
grep -Eq '(pid|net|ipc|uts|userns|cgroupns)=host' <<<"$cfg" && failc "sandbox shares a host namespace" || pass "no host namespaces"
grep -q 'devices=0' <<<"$cfg" && pass "no host device mappings" || failc "sandbox has host devices"

echo "== 3. isolation (non-destructive)"
read -r inside outside count < <(in_runner docker exec "$SANDBOX" cat /proc/self/uid_map)
[[ "$inside" == 0 && "$outside" == "$SYSBOX_SUBID_BASE" ]] && pass "uid_map 0 -> $outside ($count)" ||
  failc "uid_map is '$inside $outside $count'"
in_runner docker exec -u 0 "$SANDBOX" sh -c '(exec 3>>/proc/sysrq-trigger) 2>/dev/null' &&
  failc "/proc/sysrq-trigger can be opened for writing" || pass "/proc/sysrq-trigger not writable"
fresh="$(in_runner docker exec -u 0 "$SANDBOX" sh -c 'd=$(mktemp -d) && mount -t proc proc "$d" 2>/dev/null || { echo nomount; exit 0; }; if (exec 3>>"$d/sysrq-trigger") 2>/dev/null; then r=writable; else r=blocked; fi; umount "$d"; rmdir "$d"; echo $r' || echo error)"
case "$fresh" in
  blocked) pass "fresh procfs sysrq-trigger not writable" ;;
  nomount) warn "sandbox image cannot mount a fresh procfs; covered by the startup probe" ;;
  *) failc "fresh procfs sysrq-trigger: $fresh" ;;
esac
in_runner docker exec "$SANDBOX" grep -q ' /proc/sys fuse ' /proc/mounts && pass "sysbox-fs serves /proc/sys" ||
  failc "/proc/sys is not virtualized by sysbox-fs"

echo "== 4. sandbox functionality"
for dir in /workspace /config; do
  # shellcheck disable=SC2016 # expanded inside the sandbox
  in_runner docker exec -u 911:911 "$SANDBOX" sh -c 'f="$1/.sysbox-verify-$$" && echo ok >"$f" && rm -f "$f"' _ "$dir" &&
    pass "$dir writable by 911:911" || failc "$dir not writable by 911:911"
done
ip_addr="$(in_runner docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}} {{end}}' "$SANDBOX" | awk '{print $1}')"
code="$(in_runner curl -s -o /dev/null -w '%{http_code}' --max-time 5 "http://$ip_addr:8000/" || true)"
[[ "$code" =~ ^[2-4][0-9][0-9]$ ]] && pass "OpenCode :8000 answers from the Runner ($code)" || failc "OpenCode :8000 on $ip_addr: '$code'"
if [[ -n "${PROXY_OPENCODE_URL:-}" ]]; then
  code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "$PROXY_OPENCODE_URL" || true)"
  [[ "$code" =~ ^[2-4][0-9][0-9]$ ]] && pass "OpenCode via prod01 proxy ($code)" || failc "proxy URL returned '$code'"
else
  warn "PROXY_OPENCODE_URL not set; check OpenCode through prod01:4000 manually"
fi
for name in ${DNS_TARGETS:-www.qq.com}; do
  in_runner docker exec "$SANDBOX" getent hosts "$name" >/dev/null && pass "DNS $name" || failc "DNS $name"
done
for url in ${HTTPS_TARGETS:-https://www.qq.com}; do
  code="$(in_runner docker exec "$SANDBOX" curl -s -o /dev/null -w '%{http_code}' --max-time 10 "$url" || true)"
  [[ "$code" =~ ^[23][0-9][0-9]$ ]] && pass "HTTPS $url ($code)" || failc "HTTPS $url returned '$code'"
done

echo "== 5. host-side workspace ownership"
volume_target="$VOLUME_MOUNT_TARGET"
volume_root="$(runner_mount_source "$volume_target")"
if [[ -z "$volume_root" && "$volume_target" != "/mnt" ]]; then
  volume_target="/mnt"
  volume_root="$(runner_mount_source /mnt)"
fi
source_in_runner="$(in_runner docker inspect -f '{{range .Mounts}}{{if eq .Destination "/workspace"}}{{.Source}}{{end}}{{end}}' "$SANDBOX")"
host_ws="$volume_root${source_in_runner#"$volume_target"}"
if [[ -n "$source_in_runner" && -d "$host_ws" ]]; then
  info "host workspace $host_ws"
  [[ "$(stat -c %u:%g "$host_ws")" == "911:911" ]] && pass "workspace root is 911:911 on the host" ||
    failc "workspace root is $(stat -c %u:%g "$host_ws") on the host"
  shifted="$(find "$host_ws" -xdev \( -uid +$((SYSBOX_SUBID_BASE - 1)) -o -gid +$((SYSBOX_SUBID_BASE - 1)) \) -print -quit)"
  [[ -z "$shifted" ]] && pass "no host-shifted IDs (tar --numeric-owner safe)" || failc "host-shifted ID: $shifted"
  info "owners: $(find "$host_ws" -xdev -printf '%U:%G\n' | sort | uniq -c | sort -rn | head -5 | tr '\n' ';')"
else
  failc "cannot resolve the host path of /workspace (got '$source_in_runner')"
fi

finish
