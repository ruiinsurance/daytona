#!/bin/sh
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# Runs inside the disposable sysbox-runc readiness probe (busybox, no
# network). Every check is non-destructive: SysRq is only *opened* for
# append, never written.
set -eu

fail() {
  echo "PROBE FAIL: $*" >&2
  exit 1
}

read -r inside outside count </proc/self/uid_map
[ "$inside" = 0 ] && [ "$outside" != 0 ] ||
  fail "uid_map is not a shifted user namespace: $inside $outside $count"

grep -q ' /proc/sys fuse ' /proc/mounts || fail "sysbox-fs is not serving /proc/sys"

if (exec 3>>/proc/sysrq-trigger) 2>/dev/null; then
  fail "/proc/sysrq-trigger can be opened for writing"
fi

mkdir -p /tmp/fresh-proc
mount -t proc proc /tmp/fresh-proc || fail "cannot mount a fresh procfs"
if (exec 3>>/tmp/fresh-proc/sysrq-trigger) 2>/dev/null; then
  umount /tmp/fresh-proc
  fail "a freshly mounted procfs exposes a writable sysrq-trigger"
fi
umount /tmp/fresh-proc

owner="$(stat -c %u:%g /probe)"
[ "$owner" = "$PROBE_UID:$PROBE_GID" ] ||
  fail "host $PROBE_UID:$PROBE_GID volume directory appears as $owner inside the sandbox"
echo root >/probe/root-created
echo uid >/probe/chowned-911
chown "$PROBE_UID:$PROBE_GID" /probe/chowned-911

if [ "$PROBE_QUOTA" != 0 ]; then
  if dd if=/dev/zero of=/quota-probe bs=1M count=96 2>/dev/null; then
    fail "64M XFS storage quota is not enforced under sysbox-runc"
  fi
  rm -f /quota-probe
fi

echo "PROBE OK uid_map=$inside:$outside:$count"
