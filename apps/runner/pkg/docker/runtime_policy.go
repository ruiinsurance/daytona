// Copyright 2025 Daytona Platforms Inc.
// SPDX-License-Identifier: AGPL-3.0

package docker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/daytonaio/common-go/pkg/utils"
	"github.com/daytonaio/runner/pkg/api/dto"
	"github.com/daytonaio/runner/pkg/models"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/system"

	common_errors "github.com/daytonaio/common-go/pkg/errors"
)

const (
	// SysboxRuntime is the only hardened OCI runtime accepted through
	// CONTAINER_RUNTIME. When it is configured, every sandbox the Runner
	// creates must use it unprivileged; there is no fallback to runc.
	SysboxRuntime = "sysbox-runc"

	// runcRuntime is the explicit spelling of Docker's default runtime.
	runcRuntime = "runc"

	// sysboxRuntimePath is where the hardened Runner image installs
	// sysbox-runc. Requiring the exact path prevents a renamed runc from
	// being registered under the sysbox-runc name.
	sysboxRuntimePath = "/usr/bin/sysbox-runc"

	// Sysbox needs ID-mapped mounts (5.12) for bind mounts and ID-mapped
	// overlayfs layers (5.19) so it never chowns a sandbox rootfs.
	sysboxMinKernelMajor = 5
	sysboxMinKernelMinor = 19

	sysboxDaemonDialTimeout = 2 * time.Second
)

// sysboxDaemon is a gRPC endpoint sysbox-runc registers every container with.
// They are only reachable while sysbox-mgr and sysbox-fs run in the same
// (outer Runner) mount namespace.
type sysboxDaemon struct {
	name   string
	socket string
}

var sysboxDaemons = []sysboxDaemon{
	{name: "sysbox-mgr", socket: "/run/sysbox/sysmgr.sock"},
	{name: "sysbox-fs", socket: "/run/sysbox/sysfs.sock"},
}

// sysboxDaemonProbe checks that the Sysbox daemons accept connections.
type sysboxDaemonProbe func(ctx context.Context) error

// ValidateContainerRuntime rejects any CONTAINER_RUNTIME other than the
// default runtime or the hardened Sysbox runtime.
func ValidateContainerRuntime(runtime string) error {
	switch runtime {
	case "", runcRuntime, SysboxRuntime:
		return nil
	default:
		return fmt.Errorf("unsupported CONTAINER_RUNTIME %q: use an empty value (Docker default runc), %q or %q", runtime, runcRuntime, SysboxRuntime)
	}
}

// verifyContainerRuntimeSupport is the startup gate. Default runc Runners
// only get the allowlist check; Sysbox Runners must prove that the inner
// dockerd, kernel, cgroups, storage driver and Sysbox daemons can host
// unprivileged Sysbox sandboxes before the Runner accepts work.
func verifyContainerRuntimeSupport(ctx context.Context, cfg DockerClientConfig, info system.Info, probe sysboxDaemonProbe) error {
	if err := ValidateContainerRuntime(cfg.ContainerRuntime); err != nil {
		return err
	}
	if cfg.ContainerRuntime != SysboxRuntime {
		return nil
	}

	var problems []string
	if cfg.GpuEnabled {
		problems = append(problems, "GPU_ENABLED=true is not supported by a Sysbox CPU Runner")
	}
	if cfg.MountKvmToAndroidSandbox {
		problems = append(problems, "MOUNT_KVM_TO_ANDROID_SANDBOX=true is not supported by a Sysbox CPU Runner")
	}
	runtime, registered := info.Runtimes[SysboxRuntime]
	if !registered {
		problems = append(problems, fmt.Sprintf("inner dockerd does not report runtime %q", SysboxRuntime))
	} else if runtime.Path != sysboxRuntimePath {
		problems = append(problems, fmt.Sprintf("runtime %q is registered with path %q, want %q", SysboxRuntime, runtime.Path, sysboxRuntimePath))
	}
	if info.Driver != "overlay2" {
		problems = append(problems, fmt.Sprintf("inner dockerd storage driver is %q, want overlay2", info.Driver))
	}
	if info.CgroupVersion != "2" {
		problems = append(problems, fmt.Sprintf("inner dockerd cgroup version is %q, want 2", info.CgroupVersion))
	}
	if err := checkSysboxKernel(info.KernelVersion); err != nil {
		problems = append(problems, err.Error())
	}
	if len(problems) > 0 {
		return fmt.Errorf("sysbox runtime prerequisites failed: %s", strings.Join(problems, "; "))
	}

	err := utils.RetryWithExponentialBackoff(ctx, "probe Sysbox daemons", 5, 500*time.Millisecond, 2*time.Second, func() error {
		return probe(ctx)
	})
	if err != nil {
		return fmt.Errorf("sysbox runtime prerequisites failed: %w", err)
	}
	return nil
}

func checkSysboxKernel(kernelVersion string) error {
	var major, minor int
	if _, err := fmt.Sscanf(kernelVersion, "%d.%d", &major, &minor); err != nil {
		return fmt.Errorf("cannot parse kernel version %q", kernelVersion)
	}
	if major < sysboxMinKernelMajor || (major == sysboxMinKernelMajor && minor < sysboxMinKernelMinor) {
		return fmt.Errorf("kernel %s is older than %d.%d", kernelVersion, sysboxMinKernelMajor, sysboxMinKernelMinor)
	}
	return nil
}

// probeSysboxDaemons dials every Sysbox daemon socket with a short timeout.
func probeSysboxDaemons(ctx context.Context) error {
	var errs []error
	for _, daemon := range sysboxDaemons {
		if err := dialSysboxDaemon(ctx, daemon); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func dialSysboxDaemon(ctx context.Context, daemon sysboxDaemon) error {
	dialer := net.Dialer{Timeout: sysboxDaemonDialTimeout}
	conn, err := dialer.DialContext(ctx, "unix", daemon.socket)
	if err != nil {
		return fmt.Errorf("%s socket %s is unavailable: %w", daemon.name, daemon.socket, err)
	}
	_ = conn.Close()
	return nil
}

// SysboxServiceHealth reports one serviceHealth entry per Sysbox component
// (sysbox-mgr, sysbox-fs, sysbox-runc) on hardened Runners, so daytona-api
// stores which Runners are Sysbox-hardened and whether Sysbox is healthy.
// Default runc Runners report nothing extra.
func (d *DockerClient) SysboxServiceHealth(ctx context.Context) []models.RunnerServiceInfo {
	if !d.isSysboxRuntime() {
		return nil
	}
	services := make([]models.RunnerServiceInfo, 0, len(sysboxDaemons)+1)
	for _, daemon := range sysboxDaemons {
		err := dialSysboxDaemon(ctx, daemon)
		services = append(services, models.RunnerServiceInfo{ServiceName: daemon.name, Healthy: err == nil, Err: err})
	}
	runtime := models.RunnerServiceInfo{ServiceName: SysboxRuntime, Healthy: true}
	if info, err := d.apiClient.Info(ctx); err != nil {
		runtime.Healthy, runtime.Err = false, fmt.Errorf("inspect dockerd runtimes: %w", err)
	} else if registered, ok := info.Runtimes[SysboxRuntime]; !ok || registered.Path != sysboxRuntimePath {
		runtime.Healthy, runtime.Err = false, fmt.Errorf("dockerd does not report %s at %s", SysboxRuntime, sysboxRuntimePath)
	}
	return append(services, runtime)
}

func (d *DockerClient) isSysboxRuntime() bool {
	return d.containerRuntime == SysboxRuntime
}

// validateSandboxRuntimeSupport rejects sandbox classes a Sysbox CPU Runner
// cannot host without weakening isolation.
func (d *DockerClient) validateSandboxRuntimeSupport(sandboxDto dto.CreateSandboxDTO) error {
	if !d.isSysboxRuntime() {
		return nil
	}
	if sandboxDto.IsAndroidSandbox() {
		return common_errors.NewBadRequestError(fmt.Errorf("android-device sandboxes are not supported by a %s Runner", SysboxRuntime))
	}
	if sandboxDto.GpuQuota > 0 {
		return common_errors.NewBadRequestError(fmt.Errorf("GPU sandboxes are not supported by a %s Runner", SysboxRuntime))
	}
	return nil
}

// enforceContainerCreatePolicy is the last check before every ContainerCreate.
// On default runc Runners it is a no-op unless a HostConfig asks for Sysbox.
// On Sysbox Runners it requires the exact unprivileged Sysbox HostConfig and
// live Sysbox daemons, so no code path can fall back to (privileged) runc.
func (d *DockerClient) enforceContainerCreatePolicy(ctx context.Context, hostConfig *container.HostConfig) error {
	if err := d.validateHostConfigPolicy(hostConfig); err != nil {
		return err
	}
	if !d.isSysboxRuntime() {
		return nil
	}
	if err := d.probeSysbox(ctx); err != nil {
		return fmt.Errorf("refusing to create sandbox while Sysbox is unhealthy: %w", err)
	}
	return nil
}

func (d *DockerClient) probeSysbox(ctx context.Context) error {
	if d.sysboxProbe != nil {
		return d.sysboxProbe(ctx)
	}
	return probeSysboxDaemons(ctx)
}

func (d *DockerClient) validateHostConfigPolicy(hostConfig *container.HostConfig) error {
	if hostConfig == nil {
		if d.isSysboxRuntime() {
			return errors.New("refusing to create sandbox without an explicit HostConfig")
		}
		return nil
	}
	if !d.isSysboxRuntime() && hostConfig.Runtime != SysboxRuntime {
		return nil
	}

	var violations []string
	if hostConfig.Runtime != SysboxRuntime {
		violations = append(violations, fmt.Sprintf("runtime %q (want %q)", hostConfig.Runtime, SysboxRuntime))
	}
	if hostConfig.Privileged {
		violations = append(violations, "privileged mode")
	}
	if hostConfig.PidMode.IsHost() {
		violations = append(violations, "host PID namespace")
	}
	if hostConfig.NetworkMode.IsHost() {
		violations = append(violations, "host network namespace")
	}
	if hostConfig.IpcMode.IsHost() {
		violations = append(violations, "host IPC namespace")
	}
	if hostConfig.UTSMode.IsHost() {
		violations = append(violations, "host UTS namespace")
	}
	if hostConfig.UsernsMode.IsHost() {
		violations = append(violations, "host user namespace")
	}
	if hostConfig.CgroupnsMode.IsHost() {
		violations = append(violations, "host cgroup namespace")
	}
	if len(hostConfig.Devices) > 0 {
		violations = append(violations, "host device mappings")
	}
	if len(hostConfig.DeviceRequests) > 0 {
		violations = append(violations, "device requests")
	}
	if len(violations) > 0 {
		return fmt.Errorf("refusing to create sandbox: Sysbox policy violation: %s", strings.Join(violations, ", "))
	}
	return nil
}
