// Copyright Daytona Platforms Inc.
// SPDX-License-Identifier: AGPL-3.0

package docker

import (
	"context"
	"fmt"
)

func (d *DockerClient) Ping(ctx context.Context) error {
	_, err := d.apiClient.Ping(ctx)
	if err != nil {
		return fmt.Errorf("docker ping failed: %w", err)
	}
	// A Sysbox Runner whose daemons died cannot create or start sandboxes,
	// so report it unhealthy instead of letting the scheduler use it.
	if d.isSysboxRuntime() {
		if err := d.probeSysbox(ctx); err != nil {
			return fmt.Errorf("sysbox health check failed: %w", err)
		}
	}
	return nil
}
