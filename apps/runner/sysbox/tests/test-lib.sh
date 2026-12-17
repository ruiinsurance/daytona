#!/usr/bin/env bash
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# Unit tests for apps/runner/sysbox/lib.sh. Needs bash and jq only.
#   apps/runner/sysbox/tests/test-lib.sh
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib.sh
source "$SCRIPT_DIR/../lib.sh"

failures=0
pass() { printf 'ok   %s\n' "$1"; }
fail() {
  printf 'FAIL %s\n' "$1" >&2
  failures=$((failures + 1))
}
expect_true() {
  local name="$1"
  shift
  if "$@" 2>/dev/null; then pass "$name"; else fail "$name"; fi
}
expect_false() {
  local name="$1"
  shift
  if "$@" 2>/dev/null; then fail "$name"; else pass "$name"; fi
}

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# kernel_at_least
expect_true "kernel 6.12 EL10 accepted" kernel_at_least "6.12.0-264.16.1.el10_3.x86_64" 5.19
expect_true "kernel 5.19 accepted" kernel_at_least "5.19.0" 5.19
expect_false "kernel 5.15 rejected" kernel_at_least "5.15.0-100-generic" 5.19
expect_false "kernel 5.4 TencentOS rejected" kernel_at_least "5.4.241-24.0017.41.1" 5.19
expect_false "garbage kernel rejected" kernel_at_least "linux" 5.19

# paths_overlap
expect_true "same path overlaps" paths_overlap /var/lib/docker /var/lib/docker/
expect_true "child overlaps parent" paths_overlap /app/runner/docker /app/runner
expect_true "parent overlaps child" paths_overlap /mnt /mnt/sysbox
expect_false "siblings do not overlap" paths_overlap /app/runner-sysbox /app/runner
expect_false "prefix is not overlap" paths_overlap /var/lib/sysbox /var/lib/sysbox2

# docker root / volume detection
mkdir -p "$work/dockerroot/overlay2" "$work/vols/daytona-volume-abc" "$work/empty"
expect_true "docker root detected" looks_like_docker_root "$work/dockerroot"
expect_false "empty dir is not docker root" looks_like_docker_root "$work/empty"
expect_true "daytona volumes detected" contains_daytona_volumes "$work/vols"
expect_false "no daytona volumes in empty dir" contains_daytona_volumes "$work/empty"

# merge_daemon_config preserves office02's mounted settings
cat >"$work/office02.json" <<'JSON'
{
  "insecure-registries": ["registry:6000"],
  "dns": ["192.168.241.48", "192.168.241.49"]
}
JSON
expect_true "office02 daemon.json merges" merge_daemon_config "$work/office02.json" "$work/merged.json"
expect_true "insecure-registries preserved" jq -e '."insecure-registries" == ["registry:6000"]' "$work/merged.json"
expect_true "dns preserved" jq -e '.dns == ["192.168.241.48", "192.168.241.49"]' "$work/merged.json"
expect_true "sysbox-runc registered" jq -e '.runtimes["sysbox-runc"] == {"path": "/usr/bin/sysbox-runc"}' "$work/merged.json"
expect_false "default-runtime untouched" jq -e 'has("default-runtime")' "$work/merged.json"
expect_true "source left untouched" jq -e 'has("runtimes") | not' "$work/office02.json"
expect_true "merge is idempotent" merge_daemon_config "$work/merged.json" "$work/merged2.json"
expect_true "idempotent output identical" cmp -s "$work/merged.json" "$work/merged2.json"

cat >"$work/other-runtime.json" <<'JSON'
{"runtimes": {"nvidia": {"path": "/usr/bin/nvidia-container-runtime"}}, "log-driver": "json-file"}
JSON
expect_true "existing runtimes kept" merge_daemon_config "$work/other-runtime.json" "$work/merged-other.json"
expect_true "nvidia runtime preserved" jq -e '.runtimes.nvidia.path == "/usr/bin/nvidia-container-runtime" and ."log-driver" == "json-file"' "$work/merged-other.json"

echo '{"runtimes": {"sysbox-runc": {"path": "/usr/bin/runc"}}}' >"$work/alias.json"
expect_false "sysbox-runc aliased to runc rejected" merge_daemon_config "$work/alias.json" "$work/out.json"
echo '{"userns-remap": "default"}' >"$work/userns.json"
expect_false "userns-remap rejected" merge_daemon_config "$work/userns.json" "$work/out.json"
echo '{"default-runtime": "sysbox-runc"}' >"$work/default.json"
expect_false "default-runtime sysbox rejected" merge_daemon_config "$work/default.json" "$work/out.json"
echo '["not", "an", "object"]' >"$work/array.json"
expect_false "non-object rejected" merge_daemon_config "$work/array.json" "$work/out.json"
expect_false "missing source rejected" merge_daemon_config "$work/missing.json" "$work/out.json"
expect_false "no partial output left" test -e "$work/out.json"

# daemon_config_preserved catches dropped keys
echo '{"runtimes": {"sysbox-runc": {"path": "/usr/bin/sysbox-runc"}}}' >"$work/dropped.json"
expect_false "dropped dns detected" daemon_config_preserved "$work/office02.json" "$work/dropped.json"

# runtime_registered
expect_true "docker info runtime ok" runtime_registered '{"runc":{"path":"runc"},"sysbox-runc":{"path":"/usr/bin/sysbox-runc"}}'
expect_false "missing runtime rejected" runtime_registered '{"runc":{"path":"runc"}}'
expect_false "aliased runtime rejected" runtime_registered '{"sysbox-runc":{"path":"/usr/bin/runc"}}'

# sysbox_mgr_capabilities_ok
cat >"$work/mgr-ok.log" <<'LOG'
level=info msg="ID-mapped mounts supported by kernel: yes"
level=info msg="Overlayfs on ID-mapped mounts supported by kernel: yes"
LOG
cat >"$work/mgr-no-ovfs.log" <<'LOG'
level=info msg="ID-mapped mounts supported by kernel: yes"
level=info msg="Overlayfs on ID-mapped mounts supported by kernel: no"
LOG
expect_true "mgr capabilities accepted" sysbox_mgr_capabilities_ok "$work/mgr-ok.log"
expect_false "mgr without ovfs idmap rejected" sysbox_mgr_capabilities_ok "$work/mgr-no-ovfs.log"

# grpc_socket_alive must not trust a plain file
touch "$work/not-a-socket"
expect_false "non-socket rejected" grpc_socket_alive "$work/not-a-socket"

# parse_egress_deny_entry
expect_true "bare IPv4 accepted" test "$(parse_egress_deny_entry "192.168.7.11")" = "192.168.7.11 all -"
expect_true "IPv4:all accepted" test "$(parse_egress_deny_entry "192.168.7.11:all")" = "192.168.7.11 all -"
expect_true "CIDR accepted" test "$(parse_egress_deny_entry "169.254.0.0/16")" = "169.254.0.0/16 all -"
expect_true "CIDR/0 accepted" test "$(parse_egress_deny_entry "0.0.0.0/0:all")" = "0.0.0.0/0 all -"
expect_true "CIDR/32:port accepted" test "$(parse_egress_deny_entry "10.171.0.9/32:6000")" = "10.171.0.9/32 both 6000"
expect_true "IPv4:port accepted" test "$(parse_egress_deny_entry "10.171.0.9:6000")" = "10.171.0.9 both 6000"
expect_true "IPv4:tcp:port accepted" test "$(parse_egress_deny_entry "10.171.0.9:tcp:5434")" = "10.171.0.9 tcp 5434"
expect_true "IPv4:udp:port accepted" test "$(parse_egress_deny_entry "10.171.0.9:udp:53")" = "10.171.0.9 udp 53"
expect_false "empty entry rejected" parse_egress_deny_entry ""
expect_false "hostname rejected" parse_egress_deny_entry "registry:6000"
expect_false "trailing colon rejected" parse_egress_deny_entry "10.171.0.9:"
expect_false "leading colon rejected" parse_egress_deny_entry ":6000"
expect_false "bad octet rejected" parse_egress_deny_entry "10.171.0.256:6000"
expect_false "octal octet rejected" parse_egress_deny_entry "10.171.00.9:6000"
expect_false "bad CIDR prefix rejected" parse_egress_deny_entry "10.171.0.0/33"
expect_false "port 0 rejected" parse_egress_deny_entry "10.171.0.9:0"
expect_false "port 65536 rejected" parse_egress_deny_entry "10.171.0.9:65536"
expect_false "leading zero port rejected" parse_egress_deny_entry "10.171.0.9:080"
expect_false "unknown proto rejected" parse_egress_deny_entry "10.171.0.9:icmp:80"
expect_false "too many colons rejected" parse_egress_deny_entry "10.171.0.9:tcp:80:90"

if ((failures > 0)); then
  printf '%d lib.sh test(s) failed\n' "$failures" >&2
  exit 1
fi
printf 'lib.sh tests: OK\n'
