#!/usr/bin/env bash
# shellcheck disable=SC2034 # constants are used by the scripts sourcing this file
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# Pure helpers shared by the Sysbox Runner supervisor, its healthcheck and
# their tests. Nothing in this file starts processes or mutates the host.

SYSBOX_RUNTIME_NAME="sysbox-runc"
SYSBOX_RUNTIME_PATH="/usr/bin/sysbox-runc"
SYSBOX_MIN_KERNEL="5.19"
SYSBOX_MGR_SOCKET="/run/sysbox/sysmgr.sock"
SYSBOX_FS_SOCKET="/run/sysbox/sysfs.sock"

log() {
  printf '%s [sysbox-supervisor] %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >&2
}

die() {
  log "FATAL: $*"
  exit 1
}

# kernel_at_least <version> <minimum>: compares the numeric major.minor prefix.
kernel_at_least() {
  local version="$1" minimum="$2" major minor min_major min_minor
  if ! [[ "$version" =~ ^([0-9]+)\.([0-9]+) ]]; then
    return 1
  fi
  major="${BASH_REMATCH[1]}"
  minor="${BASH_REMATCH[2]}"
  [[ "$minimum" =~ ^([0-9]+)\.([0-9]+)$ ]] || return 1
  min_major="${BASH_REMATCH[1]}"
  min_minor="${BASH_REMATCH[2]}"
  ((major > min_major || (major == min_major && minor >= min_minor)))
}

# canonical_dir <path>: prints the absolute physical path of an existing dir.
canonical_dir() {
  (cd -P -- "$1" 2>/dev/null && pwd -P)
}

# paths_overlap <a> <b>: true when either canonical path contains the other.
paths_overlap() {
  local first="${1%/}" second="${2%/}"
  [[ -n "$first" && -n "$second" ]] || return 1
  [[ "$first" == "$second" || "$first" == "$second/"* || "$second" == "$first/"* ]]
}

# looks_like_docker_root <dir>: Docker data roots always carry these entries.
looks_like_docker_root() {
  local dir="$1"
  [[ -d "$dir/overlay2" || -d "$dir/containers" || -d "$dir/image" ]]
}

# contains_daytona_volumes <dir>: refuse anything holding Daytona volume data.
contains_daytona_volumes() {
  compgen -G "$1/daytona-volume-*" >/dev/null
}

# merge_daemon_config <source.json> <target.json>
# Copies the mounted dockerd config and registers sysbox-runc without touching
# any other key (insecure-registries, dns, ...). Fails closed on settings that
# are incompatible with Sysbox or that alias sysbox-runc to another binary.
merge_daemon_config() {
  local source="$1" target="$2" tmp
  [[ -r "$source" ]] || {
    log "dockerd config $source is not readable"
    return 1
  }
  jq -e 'type == "object"' "$source" >/dev/null 2>&1 || {
    log "dockerd config $source is not a JSON object"
    return 1
  }
  if jq -e 'has("userns-remap")' "$source" >/dev/null; then
    log "dockerd config sets userns-remap, which Sysbox does not support"
    return 1
  fi
  if jq -e --arg name "$SYSBOX_RUNTIME_NAME" --arg path "$SYSBOX_RUNTIME_PATH" \
    '(.runtimes // {}) | has($name) and (.[$name] != {"path": $path})' "$source" >/dev/null; then
    log "dockerd config already defines $SYSBOX_RUNTIME_NAME with a different definition"
    return 1
  fi
  if jq -e --arg name "$SYSBOX_RUNTIME_NAME" '(."default-runtime" // "runc") == $name' "$source" >/dev/null; then
    log "dockerd config sets default-runtime=$SYSBOX_RUNTIME_NAME; keep runc as default and let the Runner select Sysbox explicitly"
    return 1
  fi
  tmp="$(mktemp "${target}.XXXXXX")"
  if ! jq --arg name "$SYSBOX_RUNTIME_NAME" --arg path "$SYSBOX_RUNTIME_PATH" \
    '.runtimes = ((.runtimes // {}) + {($name): {"path": $path}})' "$source" >"$tmp"; then
    rm -f "$tmp"
    return 1
  fi
  if ! daemon_config_preserved "$source" "$tmp"; then
    rm -f "$tmp"
    log "merged dockerd config does not preserve the mounted settings"
    return 1
  fi
  chmod 0644 "$tmp"
  mv -f "$tmp" "$target"
}

# daemon_config_preserved <source.json> <merged.json>: every mounted key
# (other than the runtimes map we extend) must be byte-for-byte identical.
daemon_config_preserved() {
  local source="$1" merged="$2"
  jq -e -n --slurpfile s "$source" --slurpfile m "$merged" \
    --arg name "$SYSBOX_RUNTIME_NAME" --arg path "$SYSBOX_RUNTIME_PATH" '
      ($s[0] | del(.runtimes)) == ($m[0] | del(.runtimes))
      and ((($s[0].runtimes // {}) | to_entries) - (($m[0].runtimes // {}) | to_entries) == [])
      and ($m[0].runtimes[$name] == {"path": $path})
    ' >/dev/null
}

# runtime_registered <docker info Runtimes JSON>: sysbox-runc must point at
# the pinned binary, never at runc under another name.
runtime_registered() {
  jq -e --arg name "$SYSBOX_RUNTIME_NAME" --arg path "$SYSBOX_RUNTIME_PATH" \
    '.[$name].path == $path' <<<"$1" >/dev/null 2>&1
}

# sysbox_mgr_capabilities_ok <sysbox-mgr log>: sysbox-mgr must have verified
# ID-mapped mounts and overlayfs-on-ID-mapped-mounts on its data root, which
# guarantees no rootfs chown and unshifted bind-mount ownership.
sysbox_mgr_capabilities_ok() {
  local logfile="$1"
  grep -q 'ID-mapped mounts supported by kernel: yes' "$logfile" &&
    grep -q 'Overlayfs on ID-mapped mounts supported by kernel: yes' "$logfile"
}

# grpc_socket_alive <socket>: a gRPC server answers any HTTP/2 POST with
# status 200 (the RPC error travels in trailers). Proves a live server, not
# just a leftover socket file.
grpc_socket_alive() {
  local socket="$1" code
  [[ -S "$socket" ]] || return 1
  code="$(curl -sS --max-time 2 --http2-prior-knowledge --unix-socket "$socket" \
    -o /dev/null -w '%{http_code}' -X POST \
    -H 'content-type: application/grpc' -H 'te: trailers' \
    http://localhost/grpc.health.v1.Health/Check 2>/dev/null)" || return 1
  [[ "$code" == "200" ]]
}

# is_valid_ipv4_cidr <value>: strict IPv4 address or IPv4/prefix (no octal).
is_valid_ipv4_cidr() {
  local input="$1" ip prefix octet
  local -a octets
  if [[ "$input" == */* ]]; then
    ip="${input%/*}"
    prefix="${input#*/}"
    [[ "$prefix" =~ ^(0|[1-9][0-9]?)$ ]] || return 1
    ((prefix >= 0 && prefix <= 32)) || return 1
  else
    ip="$input"
  fi
  [[ "$ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || return 1
  IFS='.' read -r -a octets <<<"$ip"
  ((${#octets[@]} == 4)) || return 1
  for octet in "${octets[@]}"; do
    [[ "$octet" =~ ^(0|[1-9][0-9]{0,2})$ ]] || return 1
    ((octet >= 0 && octet <= 255)) || return 1
  done
  return 0
}

# is_valid_port <value>: TCP/UDP port 1..65535 (no leading zero).
is_valid_port() {
  local port="$1"
  [[ "$port" =~ ^[1-9][0-9]{0,4}$ ]] || return 1
  ((port >= 1 && port <= 65535))
}

# parse_egress_deny_entry <raw>: validates and prints "<dest> <proto> <port>".
# Accepted formats (IPv4 or IPv4/CIDR):
#   <dest> | <dest>:all | <dest>:<port> | <dest>:tcp:<port> | <dest>:udp:<port>
# <proto> is one of: all, both (tcp+udp), tcp, udp.
parse_egress_deny_entry() {
  local raw="$1" dest proto port
  local -a parts
  [[ -n "$raw" && "$raw" != *: && "$raw" != :* ]] || return 1
  IFS=':' read -r -a parts <<<"$raw"
  case "${#parts[@]}" in
    1)
      dest="${parts[0]}"
      proto="all"
      port="-"
      ;;
    2)
      dest="${parts[0]}"
      if [[ "${parts[1]}" == "all" ]]; then
        proto="all"
        port="-"
      else
        is_valid_port "${parts[1]}" || return 1
        proto="both"
        port="${parts[1]}"
      fi
      ;;
    3)
      dest="${parts[0]}"
      proto="${parts[1]}"
      port="${parts[2]}"
      [[ "$proto" == "tcp" || "$proto" == "udp" ]] || return 1
      is_valid_port "$port" || return 1
      ;;
    *)
      return 1
      ;;
  esac
  is_valid_ipv4_cidr "$dest" || return 1
  printf '%s %s %s\n' "$dest" "$proto" "$port"
}
