// Copyright 2025 Daytona Platforms Inc.
// SPDX-License-Identifier: AGPL-3.0

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/daytonaio/runner/pkg/api/dto"
	"github.com/daytonaio/runner/pkg/common"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	common_errors "github.com/daytonaio/common-go/pkg/errors"
)

const (
	sysboxTestSandboxID  = "44444444-4444-4444-8444-444444444444"
	sysboxTestOriginalID = "55555555-5555-4555-8555-555555555555"
	sysboxTestSnapshot   = "registry:6000/daytona/daytona-test:daytona"
)

// fakeSysboxDockerAPI implements the Docker API calls used by the create,
// recovery, resize and startup paths. Any other call panics on the nil
// embedded interface, which makes unexpected Docker traffic visible.
type fakeSysboxDockerAPI struct {
	client.APIClient

	mu             sync.Mutex
	info           system.Info
	containers     map[string]container.InspectResponse
	createdHosts   []*container.HostConfig
	renames        [][2]string
	networkCreates int
	pingErr        error
}

func newFakeSysboxDockerAPI(info system.Info) *fakeSysboxDockerAPI {
	return &fakeSysboxDockerAPI{info: info, containers: map[string]container.InspectResponse{}}
}

func (f *fakeSysboxDockerAPI) Info(context.Context) (system.Info, error) {
	return f.info, nil
}

func (f *fakeSysboxDockerAPI) Ping(context.Context) (types.Ping, error) {
	return types.Ping{}, f.pingErr
}

func (f *fakeSysboxDockerAPI) NetworkInspect(context.Context, string, network.InspectOptions) (network.Inspect, error) {
	return network.Inspect{}, nil
}

func (f *fakeSysboxDockerAPI) NetworkCreate(context.Context, string, network.CreateOptions) (network.CreateResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.networkCreates++
	return network.CreateResponse{}, nil
}

func (f *fakeSysboxDockerAPI) ContainerInspect(_ context.Context, id string) (container.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inspected, ok := f.containers[id]
	if !ok {
		return container.InspectResponse{}, fmt.Errorf("no such container %s: %w", id, errdefs.ErrNotFound)
	}
	return inspected, nil
}

func (f *fakeSysboxDockerAPI) ContainerList(context.Context, container.ListOptions) ([]container.Summary, error) {
	return nil, nil
}

func (f *fakeSysboxDockerAPI) ImageInspect(context.Context, string, ...client.ImageInspectOption) (image.InspectResponse, error) {
	var inspected image.InspectResponse
	err := json.Unmarshal([]byte(`{"Id":"sha256:test","Architecture":"amd64","Config":{"Entrypoint":["/usr/bin/entrypoint"]}}`), &inspected)
	return inspected, err
}

func (f *fakeSysboxDockerAPI) ContainerCreate(_ context.Context, _ *container.Config, hostConfig *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, name string) (container.CreateResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createdHosts = append(f.createdHosts, hostConfig)
	return container.CreateResponse{ID: name}, nil
}

func (f *fakeSysboxDockerAPI) ContainerRename(_ context.Context, from, to string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renames = append(f.renames, [2]string{from, to})
	return nil
}

func (f *fakeSysboxDockerAPI) createdHostConfigs() []*container.HostConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*container.HostConfig(nil), f.createdHosts...)
}

func healthySysboxInfo() system.Info {
	return system.Info{
		Driver:        "overlay2",
		DriverStatus:  [][2]string{{"Backing Filesystem", "xfs"}},
		CgroupVersion: "2",
		KernelVersion: "6.12.0-264.16.1.el10_3.x86_64",
		Runtimes: map[string]system.RuntimeWithStatus{
			"runc":        {Runtime: system.Runtime{Path: "runc"}},
			SysboxRuntime: {Runtime: system.Runtime{Path: sysboxRuntimePath}},
		},
		DefaultRuntime: "runc",
	}
}

func countingProbe(calls *atomic.Int32, err error) sysboxDaemonProbe {
	return func(context.Context) error {
		calls.Add(1)
		return err
	}
}

func newPolicyTestDockerClient(api client.APIClient, runtime string, probe sysboxDaemonProbe) *DockerClient {
	return &DockerClient{
		apiClient:        api,
		logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		pullTracker:      &common.Tracker[string]{},
		volumeMutexes:    make(map[string]*sync.Mutex),
		daemonPath:       "/usr/local/bin/daytona-daemon",
		filesystem:       "xfs",
		containerRuntime: runtime,
		sysboxProbe:      probe,
	}
}

func hardenedSandboxDTO(t *testing.T, root string) dto.CreateSandboxDTO {
	t.Helper()
	subpath := "sandboxes/" + sysboxTestSandboxID + "/workspace"
	workspace := localWorkspaceTestPath(root, testVolumeID, sysboxTestSandboxID)
	mustWriteTestFile(t, filepath.Join(workspace, "restored.txt"))
	requireExisting := true
	skipStart := true
	return dto.CreateSandboxDTO{
		Id:           sysboxTestSandboxID,
		Snapshot:     sysboxTestSnapshot,
		OsUser:       "abc",
		CpuQuota:     2,
		MemoryQuota:  4,
		StorageQuota: 10,
		Volumes: []dto.VolumeDTO{
			{VolumeId: testVolumeID, MountPath: "/workspace", Subpath: &subpath, Backend: localVolumeBackend},
			{VolumeId: testVolumeID, MountPath: "/config", Subpath: &subpath, Backend: localVolumeBackend},
		},
		RequireExistingLocalWorkspace: &requireExisting,
		SkipStart:                     &skipStart,
	}
}

func assertHardenedHostConfig(t *testing.T, hostConfig *container.HostConfig) {
	t.Helper()
	if hostConfig == nil {
		t.Fatal("HostConfig is nil")
	}
	if hostConfig.Runtime != SysboxRuntime {
		t.Fatalf("Runtime = %q, want %q", hostConfig.Runtime, SysboxRuntime)
	}
	if hostConfig.Privileged {
		t.Fatal("Privileged = true, want false")
	}
	if hostConfig.PidMode.IsHost() || hostConfig.NetworkMode.IsHost() || hostConfig.IpcMode.IsHost() ||
		hostConfig.UTSMode.IsHost() || hostConfig.UsernsMode.IsHost() || hostConfig.CgroupnsMode.IsHost() {
		t.Fatalf("HostConfig shares a host namespace: %+v", hostConfig)
	}
	if len(hostConfig.Devices) != 0 || len(hostConfig.DeviceRequests) != 0 {
		t.Fatalf("HostConfig exposes devices: devices=%v requests=%v", hostConfig.Devices, hostConfig.DeviceRequests)
	}
}

func TestValidateContainerRuntimeAllowsOnlyDefaultAndSysbox(t *testing.T) {
	for _, runtime := range []string{"", "runc", SysboxRuntime} {
		if err := ValidateContainerRuntime(runtime); err != nil {
			t.Errorf("ValidateContainerRuntime(%q) = %v, want nil", runtime, err)
		}
	}
	for _, runtime := range []string{"sysbox", "runsc", "kata", "nvidia", "Sysbox-Runc", " sysbox-runc"} {
		if err := ValidateContainerRuntime(runtime); err == nil {
			t.Errorf("ValidateContainerRuntime(%q) = nil, want rejection", runtime)
		}
	}
}

func TestGetContainerHostConfigSysboxIsUnprivileged(t *testing.T) {
	d := newPolicyTestDockerClient(nil, SysboxRuntime, nil)
	sandbox := dto.CreateSandboxDTO{Id: sysboxTestSandboxID, CpuQuota: 2, MemoryQuota: 4, StorageQuota: 10}

	hostConfig, err := d.getContainerHostConfig(sandbox, []string{"/mnt/src/:/workspace/"}, nil)
	if err != nil {
		t.Fatalf("getContainerHostConfig() error = %v", err)
	}
	assertHardenedHostConfig(t, hostConfig)
	if got := hostConfig.StorageOpt["size"]; got != "10G" {
		t.Fatalf("StorageOpt[size] = %q, want 10G (XFS quota must still apply under Sysbox)", got)
	}
	if hostConfig.Resources.CPUQuota != 200000 || hostConfig.Resources.Memory != common.GBToBytes(4) {
		t.Fatalf("resource limits changed under Sysbox: %+v", hostConfig.Resources)
	}
}

func TestGetContainerHostConfigDefaultRuntimeUnchanged(t *testing.T) {
	sandbox := dto.CreateSandboxDTO{Id: sysboxTestSandboxID, CpuQuota: 2, MemoryQuota: 4, StorageQuota: 10}

	tests := []struct {
		name           string
		runtime        string
		gpuIndex       *int
		wantRuntime    string
		wantPrivileged bool
	}{
		{name: "unset runtime CPU sandbox", runtime: "", wantRuntime: "", wantPrivileged: true},
		{name: "explicit runc CPU sandbox", runtime: "runc", wantRuntime: "runc", wantPrivileged: true},
		{name: "unset runtime GPU sandbox", runtime: "", gpuIndex: new(int), wantRuntime: "", wantPrivileged: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newPolicyTestDockerClient(nil, tt.runtime, nil)
			hostConfig, err := d.getContainerHostConfig(sandbox, nil, tt.gpuIndex)
			if err != nil {
				t.Fatalf("getContainerHostConfig() error = %v", err)
			}
			if hostConfig.Runtime != tt.wantRuntime || hostConfig.Privileged != tt.wantPrivileged {
				t.Fatalf("Runtime=%q Privileged=%t, want Runtime=%q Privileged=%t", hostConfig.Runtime, hostConfig.Privileged, tt.wantRuntime, tt.wantPrivileged)
			}
			if err := d.enforceContainerCreatePolicy(context.Background(), hostConfig); err != nil {
				t.Fatalf("default runtime HostConfig rejected: %v", err)
			}
		})
	}
}

func TestVerifyContainerRuntimeSupportDefaultRuntimeSkipsSysboxChecks(t *testing.T) {
	var calls atomic.Int32
	for _, runtime := range []string{"", "runc"} {
		err := verifyContainerRuntimeSupport(context.Background(), DockerClientConfig{ContainerRuntime: runtime}, system.Info{}, countingProbe(&calls, errors.New("down")))
		if err != nil {
			t.Fatalf("runtime %q rejected: %v", runtime, err)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("Sysbox probe called %d times for default runtime", calls.Load())
	}
}

func TestVerifyContainerRuntimeSupportFailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		cfg     DockerClientConfig
		mutate  func(*system.Info)
		probe   error
		wantErr string
	}{
		{name: "unknown runtime", cfg: DockerClientConfig{ContainerRuntime: "runsc"}, wantErr: "unsupported CONTAINER_RUNTIME"},
		{name: "runtime not registered", mutate: func(i *system.Info) { delete(i.Runtimes, SysboxRuntime) }, wantErr: "does not report runtime"},
		{name: "runtime aliased to another binary", mutate: func(i *system.Info) {
			i.Runtimes[SysboxRuntime] = system.RuntimeWithStatus{Runtime: system.Runtime{Path: "/usr/bin/runc"}}
		}, wantErr: "registered with path"},
		{name: "GPU enabled", cfg: DockerClientConfig{GpuEnabled: true}, wantErr: "GPU_ENABLED"},
		{name: "KVM for android", cfg: DockerClientConfig{MountKvmToAndroidSandbox: true}, wantErr: "MOUNT_KVM_TO_ANDROID_SANDBOX"},
		{name: "unsupported storage driver", mutate: func(i *system.Info) { i.Driver = "vfs" }, wantErr: "storage driver"},
		{name: "cgroup v1", mutate: func(i *system.Info) { i.CgroupVersion = "1" }, wantErr: "cgroup version"},
		{name: "kernel 5.4", mutate: func(i *system.Info) { i.KernelVersion = "5.4.241-24.0017.41.1" }, wantErr: "older than 5.19"},
		{name: "kernel 5.15", mutate: func(i *system.Info) { i.KernelVersion = "5.15.0-100-generic" }, wantErr: "older than 5.19"},
		{name: "unparseable kernel", mutate: func(i *system.Info) { i.KernelVersion = "unknown" }, wantErr: "cannot parse kernel"},
		{name: "daemons down", probe: errors.New("sysmgr.sock refused"), wantErr: "sysmgr.sock refused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.cfg
			if cfg.ContainerRuntime == "" {
				cfg.ContainerRuntime = SysboxRuntime
			}
			info := healthySysboxInfo()
			if tt.mutate != nil {
				tt.mutate(&info)
			}
			var calls atomic.Int32
			err := verifyContainerRuntimeSupport(context.Background(), cfg, info, countingProbe(&calls, tt.probe))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("verifyContainerRuntimeSupport() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestVerifyContainerRuntimeSupportAcceptsHealthySysbox(t *testing.T) {
	var calls atomic.Int32
	err := verifyContainerRuntimeSupport(context.Background(), DockerClientConfig{ContainerRuntime: SysboxRuntime}, healthySysboxInfo(), countingProbe(&calls, nil))
	if err != nil {
		t.Fatalf("healthy Sysbox rejected: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("Sysbox probe called %d times, want 1", calls.Load())
	}
}

func TestNewDockerClientFailsClosedWithoutRegisteredSysbox(t *testing.T) {
	info := healthySysboxInfo()
	delete(info.Runtimes, SysboxRuntime)
	api := newFakeSysboxDockerAPI(info)
	var calls atomic.Int32

	d, err := NewDockerClient(context.Background(), DockerClientConfig{
		ApiClient:        api,
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		LocalVolumeRoot:  trustedTempRoot(t),
		ContainerRuntime: SysboxRuntime,
		sysboxProbe:      countingProbe(&calls, nil),
	})
	if err == nil || d != nil {
		t.Fatalf("NewDockerClient() = %v, %v; want startup failure", d, err)
	}
	if api.networkCreates != 0 {
		t.Fatalf("startup mutated Docker before failing closed: %d network creates", api.networkCreates)
	}
}

func TestNewDockerClientFailsClosedOnUnknownRuntime(t *testing.T) {
	api := newFakeSysboxDockerAPI(healthySysboxInfo())
	_, err := NewDockerClient(context.Background(), DockerClientConfig{
		ApiClient:        api,
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		LocalVolumeRoot:  trustedTempRoot(t),
		ContainerRuntime: "kata",
	})
	if err == nil || !strings.Contains(err.Error(), "unsupported CONTAINER_RUNTIME") {
		t.Fatalf("NewDockerClient() error = %v, want unknown runtime rejection", err)
	}
}

func TestNewDockerClientEnablesSysboxPolicy(t *testing.T) {
	api := newFakeSysboxDockerAPI(healthySysboxInfo())
	var calls atomic.Int32
	d, err := NewDockerClient(context.Background(), DockerClientConfig{
		ApiClient:                  api,
		Logger:                     slog.New(slog.NewTextHandler(io.Discard, nil)),
		LocalVolumeRoot:            trustedTempRoot(t),
		InterSandboxNetworkEnabled: true,
		ContainerRuntime:           SysboxRuntime,
		sysboxProbe:                countingProbe(&calls, nil),
	})
	if err != nil {
		t.Fatalf("NewDockerClient() error = %v", err)
	}
	if !d.isSysboxRuntime() || d.filesystem != "xfs" {
		t.Fatalf("client runtime=%q filesystem=%q", d.containerRuntime, d.filesystem)
	}
}

func TestValidateSandboxRuntimeSupportRejectsUnsupportedClassesUnderSysbox(t *testing.T) {
	androidClass := "android"
	android := dto.CreateSandboxDTO{Id: sysboxTestSandboxID, Snapshot: sysboxTestSnapshot, SandboxClass: &androidClass}
	gpu := dto.CreateSandboxDTO{Id: sysboxTestSandboxID, GpuQuota: 1}

	sysbox := newPolicyTestDockerClient(nil, SysboxRuntime, nil)
	for name, sandbox := range map[string]dto.CreateSandboxDTO{"android": android, "gpu": gpu} {
		err := sysbox.validateSandboxRuntimeSupport(sandbox)
		if err == nil || !common_errors.IsBadRequestError(err) {
			t.Errorf("%s sandbox under Sysbox: err = %v, want bad request", name, err)
		}
	}

	runc := newPolicyTestDockerClient(nil, "", nil)
	for name, sandbox := range map[string]dto.CreateSandboxDTO{"android": android, "gpu": gpu} {
		if err := runc.validateSandboxRuntimeSupport(sandbox); err != nil {
			t.Errorf("%s sandbox under default runtime rejected: %v", name, err)
		}
	}
}

func TestEnforceContainerCreatePolicyRejectsUnsafeSysboxHostConfig(t *testing.T) {
	hardened := func() *container.HostConfig {
		return &container.HostConfig{Runtime: SysboxRuntime}
	}
	tests := map[string]func(*container.HostConfig){
		"runc fallback":     func(h *container.HostConfig) { h.Runtime = "runc" },
		"default fallback":  func(h *container.HostConfig) { h.Runtime = "" },
		"privileged":        func(h *container.HostConfig) { h.Privileged = true },
		"host pid":          func(h *container.HostConfig) { h.PidMode = "host" },
		"host network":      func(h *container.HostConfig) { h.NetworkMode = "host" },
		"host ipc":          func(h *container.HostConfig) { h.IpcMode = "host" },
		"host uts":          func(h *container.HostConfig) { h.UTSMode = "host" },
		"host userns":       func(h *container.HostConfig) { h.UsernsMode = "host" },
		"host cgroupns":     func(h *container.HostConfig) { h.CgroupnsMode = "host" },
		"kvm device":        func(h *container.HostConfig) { h.Devices = []container.DeviceMapping{{PathOnHost: "/dev/kvm"}} },
		"gpu device":        func(h *container.HostConfig) { h.DeviceRequests = []container.DeviceRequest{{Driver: "cdi"}} },
		"nil host config":   nil,
		"privileged + runc": func(h *container.HostConfig) { h.Runtime = "runc"; h.Privileged = true },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			d := newPolicyTestDockerClient(nil, SysboxRuntime, countingProbe(&calls, nil))
			var hostConfig *container.HostConfig
			if mutate != nil {
				hostConfig = hardened()
				mutate(hostConfig)
			}
			if err := d.enforceContainerCreatePolicy(context.Background(), hostConfig); err == nil {
				t.Fatalf("unsafe HostConfig accepted: %+v", hostConfig)
			}
			if calls.Load() != 0 {
				t.Fatal("policy violation should fail before probing Sysbox")
			}
		})
	}

	var calls atomic.Int32
	d := newPolicyTestDockerClient(nil, SysboxRuntime, countingProbe(&calls, nil))
	if err := d.enforceContainerCreatePolicy(context.Background(), hardened()); err != nil {
		t.Fatalf("hardened HostConfig rejected: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("Sysbox probe called %d times, want 1", calls.Load())
	}
}

func TestEnforceContainerCreatePolicyRejectsPrivilegedSysboxOnDefaultRunner(t *testing.T) {
	d := newPolicyTestDockerClient(nil, "", nil)
	err := d.enforceContainerCreatePolicy(context.Background(), &container.HostConfig{Runtime: SysboxRuntime, Privileged: true})
	if err == nil {
		t.Fatal("privileged sysbox-runc HostConfig accepted on default Runner")
	}
	if err := d.enforceContainerCreatePolicy(context.Background(), &container.HostConfig{Privileged: true}); err != nil {
		t.Fatalf("legacy privileged runc HostConfig rejected on default Runner: %v", err)
	}
}

func TestEnforceContainerCreatePolicyRejectsUnhealthySysbox(t *testing.T) {
	d := newPolicyTestDockerClient(nil, SysboxRuntime, func(context.Context) error { return errors.New("sysfs.sock refused") })
	err := d.enforceContainerCreatePolicy(context.Background(), &container.HostConfig{Runtime: SysboxRuntime})
	if err == nil || !strings.Contains(err.Error(), "Sysbox is unhealthy") {
		t.Fatalf("enforceContainerCreatePolicy() error = %v, want unhealthy rejection", err)
	}
}

func TestCreateUsesExactHardenedHostConfigUnderSysbox(t *testing.T) {
	requireTestRunnerConfig(t)
	root := trustedTempRoot(t)
	api := newFakeSysboxDockerAPI(healthySysboxInfo())
	var calls atomic.Int32
	d := newPolicyTestDockerClient(api, SysboxRuntime, countingProbe(&calls, nil))
	d.localVolumeRoot = root

	if _, _, err := d.Create(context.Background(), hardenedSandboxDTO(t, root)); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	created := api.createdHostConfigs()
	if len(created) != 1 {
		t.Fatalf("ContainerCreate calls = %d, want 1", len(created))
	}
	assertHardenedHostConfig(t, created[0])
	if calls.Load() != 1 {
		t.Fatalf("Sysbox probe called %d times before create, want 1", calls.Load())
	}
}

func TestRecoverLocalWorkspaceUsesExactHardenedHostConfigUnderSysbox(t *testing.T) {
	requireTestRunnerConfig(t)
	root := trustedTempRoot(t)
	api := newFakeSysboxDockerAPI(healthySysboxInfo())
	var calls atomic.Int32
	d := newPolicyTestDockerClient(api, SysboxRuntime, countingProbe(&calls, nil))
	d.localVolumeRoot = root
	sandbox := hardenedSandboxDTO(t, root)

	_, _, err := d.RecoverLocalWorkspace(context.Background(), sandbox, sysboxTestOriginalID, "sandboxes/"+sysboxTestSandboxID+"/workspace")
	if err != nil {
		t.Fatalf("RecoverLocalWorkspace() error = %v", err)
	}
	created := api.createdHostConfigs()
	if len(created) != 1 {
		t.Fatalf("ContainerCreate calls = %d, want 1", len(created))
	}
	assertHardenedHostConfig(t, created[0])
	want := filepath.Join(root, volumeMountPrefix+testVolumeID, "sandboxes", sysboxTestSandboxID, "workspace") + "/:/workspace/"
	if !containsString(created[0].Binds, want) {
		t.Fatalf("recovered workspace bind %q missing from %v", want, created[0].Binds)
	}
}

func TestCreateFailsClosedWhenSysboxUnhealthy(t *testing.T) {
	requireTestRunnerConfig(t)
	root := trustedTempRoot(t)
	api := newFakeSysboxDockerAPI(healthySysboxInfo())
	d := newPolicyTestDockerClient(api, SysboxRuntime, func(context.Context) error { return errors.New("sysmgr.sock refused") })
	d.localVolumeRoot = root

	_, _, err := d.Create(context.Background(), hardenedSandboxDTO(t, root))
	if err == nil || !strings.Contains(err.Error(), "Sysbox is unhealthy") {
		t.Fatalf("Create() error = %v, want Sysbox unhealthy", err)
	}
	if n := len(api.createdHostConfigs()); n != 0 {
		t.Fatalf("ContainerCreate called %d times; no fallback create is allowed", n)
	}
}

func TestCreateRejectsGpuSandboxUnderSysboxWithoutDockerCalls(t *testing.T) {
	d := newPolicyTestDockerClient(nil, SysboxRuntime, nil)
	_, _, err := d.Create(context.Background(), dto.CreateSandboxDTO{Id: sysboxTestSandboxID, GpuQuota: 1})
	if err == nil || !common_errors.IsBadRequestError(err) {
		t.Fatalf("Create() error = %v, want bad request", err)
	}
}

func TestCreateDefaultRuntimeKeepsPrivilegedRunc(t *testing.T) {
	requireTestRunnerConfig(t)
	root := trustedTempRoot(t)
	api := newFakeSysboxDockerAPI(system.Info{})
	var calls atomic.Int32
	d := newPolicyTestDockerClient(api, "", countingProbe(&calls, nil))
	d.localVolumeRoot = root

	if _, _, err := d.Create(context.Background(), hardenedSandboxDTO(t, root)); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	created := api.createdHostConfigs()
	if len(created) != 1 || created[0].Runtime != "" || !created[0].Privileged {
		t.Fatalf("default Runner HostConfig changed: %+v", created)
	}
	if calls.Load() != 0 {
		t.Fatalf("default Runner probed Sysbox %d times", calls.Load())
	}
}

func TestContainerDiskResizeRefusesLegacyPrivilegedContainerUnderSysbox(t *testing.T) {
	requireTestRunnerConfig(t)
	root := trustedTempRoot(t)
	api := newFakeSysboxDockerAPI(healthySysboxInfo())
	sandbox := hardenedSandboxDTO(t, root)
	workspace := localWorkspaceTestPath(root, testVolumeID, sysboxTestSandboxID)
	var inspected container.InspectResponse
	inspectJSON := `{"Id":"` + sysboxTestSandboxID + `","Image":"sha256:test","State":{"Running":false},` +
		`"Config":{"Image":"` + sysboxTestSnapshot + `"},"HostConfig":{"Privileged":true,"Runtime":"runc"},` +
		`"Mounts":[{"Type":"bind","Source":"` + workspace + `","Destination":"/workspace"},` +
		`{"Type":"bind","Source":"` + workspace + `","Destination":"/config"}],` +
		`"GraphDriver":{"Name":"overlay2","Data":{}}}`
	if err := json.Unmarshal([]byte(inspectJSON), &inspected); err != nil {
		t.Fatal(err)
	}
	api.containers[sysboxTestSandboxID] = inspected
	d := newPolicyTestDockerClient(api, SysboxRuntime, nil)
	d.localVolumeRoot = root

	err := d.ContainerDiskResize(context.Background(), sysboxTestSandboxID, 20, 0, 0, "resize", nil, sandbox.Volumes)
	if err == nil || !strings.Contains(err.Error(), "Sysbox policy violation") {
		t.Fatalf("ContainerDiskResize() error = %v, want policy violation", err)
	}
	if n := len(api.createdHostConfigs()); n != 0 {
		t.Fatalf("ContainerCreate called %d times for a privileged replacement", n)
	}
	if len(api.renames) != 2 || api.renames[1][1] != sysboxTestSandboxID {
		t.Fatalf("original container name was not restored: %v", api.renames)
	}
}

func TestPingReportsUnhealthySysbox(t *testing.T) {
	api := newFakeSysboxDockerAPI(system.Info{})
	sysbox := newPolicyTestDockerClient(api, SysboxRuntime, func(context.Context) error { return errors.New("sysfs.sock refused") })
	if err := sysbox.Ping(context.Background()); err == nil || !strings.Contains(err.Error(), "sysbox health check failed") {
		t.Fatalf("Ping() error = %v, want Sysbox health failure", err)
	}

	var calls atomic.Int32
	runc := newPolicyTestDockerClient(api, "", countingProbe(&calls, errors.New("unused")))
	if err := runc.Ping(context.Background()); err != nil || calls.Load() != 0 {
		t.Fatalf("default Runner Ping() = %v with %d Sysbox probes", err, calls.Load())
	}
}

func TestProbeSysboxDaemonsDialsEverySocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "sbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	original := sysboxDaemons
	t.Cleanup(func() { sysboxDaemons = original })
	mgr := filepath.Join(dir, "mgr.sock")
	fs := filepath.Join(dir, "fs.sock")
	sysboxDaemons = []sysboxDaemon{{name: "sysbox-mgr", socket: mgr}, {name: "sysbox-fs", socket: fs}}

	listener, err := net.Listen("unix", mgr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	err = probeSysboxDaemons(context.Background())
	if err == nil || !strings.Contains(err.Error(), fs) || strings.Contains(err.Error(), mgr) {
		t.Fatalf("probeSysboxDaemons() error = %v, want only %s unavailable", err, fs)
	}

	fsListener, err := net.Listen("unix", fs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fsListener.Close() })
	if err := probeSysboxDaemons(context.Background()); err != nil {
		t.Fatalf("probeSysboxDaemons() error = %v, want nil", err)
	}
}

func TestSysboxServiceHealthMarksHardenedRunner(t *testing.T) {
	dir, err := os.MkdirTemp("", "sbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	original := sysboxDaemons
	t.Cleanup(func() { sysboxDaemons = original })
	mgr := filepath.Join(dir, "mgr.sock")
	sysboxDaemons = []sysboxDaemon{{name: "sysbox-mgr", socket: mgr}, {name: "sysbox-fs", socket: filepath.Join(dir, "fs.sock")}}
	listener, err := net.Listen("unix", mgr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	if got := newPolicyTestDockerClient(newFakeSysboxDockerAPI(healthySysboxInfo()), "", nil).SysboxServiceHealth(context.Background()); got != nil {
		t.Fatalf("default Runner reported Sysbox services: %+v", got)
	}

	services := newPolicyTestDockerClient(newFakeSysboxDockerAPI(healthySysboxInfo()), SysboxRuntime, nil).SysboxServiceHealth(context.Background())
	want := map[string]bool{"sysbox-mgr": true, "sysbox-fs": false, SysboxRuntime: true}
	if len(services) != len(want) {
		t.Fatalf("services = %+v, want %v", services, want)
	}
	for _, service := range services {
		healthy, ok := want[service.ServiceName]
		if !ok || service.Healthy != healthy || (service.Err == nil) != healthy {
			t.Errorf("service %+v, want healthy=%t", service, healthy)
		}
	}

	info := healthySysboxInfo()
	info.Runtimes[SysboxRuntime] = system.RuntimeWithStatus{Runtime: system.Runtime{Path: "/usr/bin/runc"}}
	services = newPolicyTestDockerClient(newFakeSysboxDockerAPI(info), SysboxRuntime, nil).SysboxServiceHealth(context.Background())
	if last := services[len(services)-1]; last.ServiceName != SysboxRuntime || last.Healthy {
		t.Fatalf("aliased sysbox-runc reported healthy: %+v", last)
	}
}

func TestSandboxPidsLimitConfig(t *testing.T) {
	root := t.TempDir()
	sandboxDto := hardenedSandboxDTO(t, root)
	img := &image.InspectResponse{}

	// Enabled with limit 4000
	client := newPolicyTestDockerClient(newFakeSysboxDockerAPI(healthySysboxInfo()), SysboxRuntime, nil)
	client.sandboxPidsLimit = 4000
	_, hostCfg, _, err := client.getContainerConfigs(sandboxDto, img, nil, nil)
	if err != nil {
		t.Fatalf("getContainerConfigs() unexpected error: %v", err)
	}
	if hostCfg.Resources.PidsLimit == nil || *hostCfg.Resources.PidsLimit != 4000 {
		t.Fatalf("PidsLimit = %v, want 4000", hostCfg.Resources.PidsLimit)
	}

	// Unset (0) leaves PidsLimit nil (preserves default runner behavior)
	client.sandboxPidsLimit = 0
	_, hostCfg, _, err = client.getContainerConfigs(sandboxDto, img, nil, nil)
	if err != nil {
		t.Fatalf("getContainerConfigs() unexpected error: %v", err)
	}
	if hostCfg.Resources.PidsLimit != nil {
		t.Fatalf("PidsLimit = %v, want nil when unset", *hostCfg.Resources.PidsLimit)
	}

	// Disabled resource limits leaves PidsLimit nil
	client.sandboxPidsLimit = 4000
	client.resourceLimitsDisabled = true
	_, hostCfg, _, err = client.getContainerConfigs(sandboxDto, img, nil, nil)
	if err != nil {
		t.Fatalf("getContainerConfigs() unexpected error: %v", err)
	}
	if hostCfg.Resources.PidsLimit != nil {
		t.Fatalf("PidsLimit = %v, want nil when resource limits disabled", *hostCfg.Resources.PidsLimit)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
