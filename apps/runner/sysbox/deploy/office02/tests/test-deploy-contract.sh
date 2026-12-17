#!/usr/bin/env bash
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# Static contract tests for the office02 Sysbox pilot artifacts. Runs anywhere
# (bash + grep); does not touch Docker or any host.
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SYSBOX_DIR="$(cd "$DIR/../.." && pwd)"
DOCKERFILE="$(cd "$SYSBOX_DIR/.." && pwd)/Dockerfile"
OVERRIDE="$DIR/compose.sysbox.override.yml"
failures=0

check() {
  local message="$1"
  shift
  if "$@" >/dev/null 2>&1; then
    printf 'ok   %s\n' "$message"
  else
    printf 'FAIL %s\n' "$message" >&2
    failures=$((failures + 1))
  fi
}
absent() { ! grep -Eq "$1" "$2"; }
# absent_code: like absent, but ignores comment lines.
absent_code() { ! grep -Ev '^\s*#' "$2" | grep -Eq "$1"; }

# Compose override
check "override pins CONTAINER_RUNTIME=sysbox-runc" grep -Eq '^\s+CONTAINER_RUNTIME: sysbox-runc$' "$OVERRIDE"
check "override uses a private cgroup namespace" grep -Eq '^\s+cgroup: private$' "$OVERRIDE"
check "override mounts a dedicated /var/lib/sysbox" grep -Eq ':/var/lib/sysbox$' "$OVERRIDE"
check "override requires an explicit image" grep -Fq 'DAYTONA_RUNNER_SYSBOX_IMAGE:?' "$OVERRIDE"
check "override uses the Sysbox healthcheck" grep -Fq '/usr/local/bin/daytona-sysbox-healthcheck' "$OVERRIDE"
check "override allows ordered shutdown" grep -Eq '^\s+stop_grace_period: ' "$OVERRIDE"
check "override does not replace daemon.json" absent_code 'daemon\.json' "$OVERRIDE"
check "override does not touch the Docker root" absent ':/var/lib/docker' "$OVERRIDE"
check "override does not touch the volume root" absent ':/(mnt|srv/daytona-local-volumes)' "$OVERRIDE"
check "override does not change networking" absent '^\s+(network_mode|networks|ports):' "$OVERRIDE"
check "override does not default the Sysbox root into the Docker root" absent 'OFFICE02_SYSBOX_DATA_ROOT:-[^}]*(docker|volumes)' "$OVERRIDE"
check "override labels the container as sysbox-runc hardened" grep -Eq '^\s+io\.suna\.runner\.hardening: sysbox-runc$' "$OVERRIDE"
check "override records the sysbox_hardened profile" grep -Eq '^\s+RUNNER_HARDENING_PROFILE: sysbox_hardened$' "$OVERRIDE"
check "override sets default per-sandbox SANDBOX_PIDS_LIMIT" grep -Eq '^\s+SANDBOX_PIDS_LIMIT:' "$OVERRIDE"
check "override blocks sandbox input to runner ports" grep -Eq '^\s+SANDBOX_BLOCK_RUNNER_INPUT: "true"$' "$OVERRIDE"
check "supervisor validates SANDBOX_EGRESS_DENY in preflight" grep -Fq 'validate_sandbox_egress_deny' "$SYSBOX_DIR/entrypoint.sh"
check "ansible switches on runner_hardening_profile" grep -Fq "runner_hardening_profile | default('standard_runc')" "$DIR/ansible-tasks.yml"

# Host scripts
for script in preflight-host.sh verify-office02.sh rollback.sh; do
  check "$script refuses to run outside office02" grep -Fq 'require_office02' "$DIR/$script"
done
check "office02 guard checks the pilot IP" grep -Fq '192.168.7.12' "$DIR/office02-lib.sh"
check "preflight never restarts or recreates containers" absent_code 'docker compose (up|down|restart|stop|start|rm|create|run)|docker (restart|stop|start|rm|run|kill|create) |systemctl (restart|stop|start)' "$DIR/preflight-host.sh"
check "verify never restarts or recreates containers" absent_code 'docker compose (up|down|restart|stop|start|rm|create|run)|docker (restart|stop|start|rm|run|kill|create) ' "$DIR/verify-office02.sh"
check "no script writes SysRq" absent '(echo|printf)[^|]*>+ */proc/sysrq-trigger' "$DIR/verify-office02.sh"
check "no script recursively chowns" absent 'chown -R' "$DIR/preflight-host.sh"
check "rollback refuses while Sysbox sandboxes exist" grep -Fq 'refusing to roll back' "$DIR/rollback.sh"
check "rollback never uses destructive compose flags" absent 'down|--volumes|-v |prune|--force-recreate' "$DIR/rollback.sh"
check "ansible asserts office02 only" grep -Fq "192.168.7.12" "$DIR/ansible-tasks.yml"

# Image contract
check "Dockerfile keeps runner as the last (default) stage" bash -c "grep -E '^FROM ' '$DOCKERFILE' | tail -1 | grep -q 'AS runner$'"
check "Dockerfile pins Sysbox deb SHA-256" grep -Fq 'SYSBOX_DEB_SHA256_AMD64=50cde0e1124c2f028792ca66ab6b3949730ec38768dca1ef93d669802275ddd9' "$DOCKERFILE"
check "Dockerfile pins docker dind base by digest" grep -Fq 'docker:28.5.2-dind-alpine3.22@sha256:' "$DOCKERFILE"
check "Dockerfile verifies mount-s3 bytes" grep -Fq 'sha256sum /usr/local/bin/mount-s3' "$DOCKERFILE"
check "Sysbox image carries io.suna.runner.hardening=sysbox-runc" grep -Fq 'io.suna.runner.hardening="sysbox-runc"' "$DOCKERFILE"
check "Sysbox image requires a sysbox VERSION marker" grep -Fq 'case "$VERSION" in *sysbox*)' "$DOCKERFILE"
check "standard runner stage is not relabelled" bash -c "! sed -n '/AS runner\$/,\$p' '$DOCKERFILE' | grep -q 'io.suna.runner.hardening'"
check "Dockerfile does not run the Sysbox postinst" absent 'dpkg -i|apt-get install[^\n]*sysbox' "$DOCKERFILE"
check "Sysbox image uses docker-init as PID 1" grep -Fq 'ENTRYPOINT ["/usr/local/bin/docker-init", "--", "/usr/local/bin/daytona-sysbox-entrypoint"]' "$DOCKERFILE"
check "supervisor enables fsuid-map-fail-on-error" grep -Fq -- '--fsuid-map-fail-on-error' "$SYSBOX_DIR/entrypoint.sh"
check "supervisor never disables ID-mapped mounts" absent 'disable-idmapped-mount|disable-ovfs-on-idmapped-mount' "$SYSBOX_DIR/entrypoint.sh"
check "Dockerfile creates /etc/iptables for netrules persistence" grep -Fq '/etc/iptables' "$DOCKERFILE"
check "office02-lib finish exits 0 on success" grep -Fq 'exit 0' "$DIR/office02-lib.sh"
check "probe never writes SysRq" absent '(echo|printf)[^|]*>+ */proc/sysrq-trigger' "$SYSBOX_DIR/probe.sh"

if ((failures > 0)); then
  printf '%d deployment contract check(s) failed\n' "$failures" >&2
  exit 1
fi
printf 'office02 deployment contract: OK\n'
