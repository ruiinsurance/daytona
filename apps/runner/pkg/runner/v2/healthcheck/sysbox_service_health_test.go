// Copyright 2025 Daytona Platforms Inc.
// SPDX-License-Identifier: AGPL-3.0

package healthcheck

import (
	"errors"
	"testing"

	apiclient "github.com/daytonaio/daytona/libs/api-client-go"
	"github.com/daytonaio/runner/pkg/models"
)

func TestBuildServiceHealthReportsSysboxComponents(t *testing.T) {
	dockerHealth := apiclient.RunnerServiceHealth{ServiceName: "docker", Healthy: true}

	services := buildServiceHealth(dockerHealth,
		models.RunnerServiceInfo{ServiceName: "sysbox-mgr", Healthy: true},
		models.RunnerServiceInfo{ServiceName: "sysbox-fs", Healthy: false, Err: errors.New("sysfs.sock refused")},
		models.RunnerServiceInfo{ServiceName: "sysbox-runc", Healthy: true},
	)
	if len(services) != 5 || services[1].ServiceName != "local-volume" {
		t.Fatalf("service health = %#v, want docker, local-volume and three Sysbox entries", services)
	}
	if services[2].ServiceName != "sysbox-mgr" || !services[2].Healthy || services[2].ErrorReason != nil {
		t.Fatalf("sysbox-mgr entry = %#v", services[2])
	}
	if services[3].ServiceName != "sysbox-fs" || services[3].Healthy || services[3].ErrorReason == nil || *services[3].ErrorReason != "sysfs.sock refused" {
		t.Fatalf("sysbox-fs entry = %#v", services[3])
	}
	if services[4].ServiceName != "sysbox-runc" || !services[4].Healthy {
		t.Fatalf("sysbox-runc entry = %#v", services[4])
	}
}
