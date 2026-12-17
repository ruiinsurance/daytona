#!/usr/bin/env bash
# Copyright 2025 Daytona Platforms Inc.
# SPDX-License-Identifier: AGPL-3.0
#
# Container healthcheck: the Runner API must answer and both Sysbox daemons
# must serve gRPC. The supervisor already exits when a daemon dies; this
# also catches a hung daemon.
set -euo pipefail

# shellcheck source=lib.sh
source /usr/local/lib/daytona-sysbox/lib.sh

curl -fsS --max-time 5 -o /dev/null "http://127.0.0.1:${API_PORT:-3003}/"
grpc_socket_alive "$SYSBOX_MGR_SOCKET" || {
  echo "sysbox-mgr is not serving $SYSBOX_MGR_SOCKET" >&2
  exit 1
}
grpc_socket_alive "$SYSBOX_FS_SOCKET" || {
  echo "sysbox-fs is not serving $SYSBOX_FS_SOCKET" >&2
  exit 1
}
