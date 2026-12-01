// Copyright 2025 Daytona Platforms Inc.
// SPDX-License-Identifier: AGPL-3.0

package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/daytonaio/runner/pkg/api/dto"
	"github.com/daytonaio/runner/pkg/common"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
	dockerclient "github.com/docker/docker/client"
)

const (
	destroyWorkspaceSandboxID   = "11111111-1111-4111-8111-111111111111"
	destroyWorkspaceSiblingID   = "22222222-2222-4222-8222-222222222222"
	destroyWorkspaceVolumeID    = "33333333-3333-4333-8333-333333333333"
	recoveryReplacementVolumeID = "44444444-4444-4444-8444-444444444444"
	recoveryPriorVolumeID       = "55555555-5555-4555-8555-555555555555"
	recoveryOperationID         = "66666666-6666-4666-8666-666666666666"
	recoveryOtherOperationID    = "77777777-7777-4777-8777-777777777777"
)

func TestRemoveLocalWorkspaceDeletesOnlyExactSandboxSlice(t *testing.T) {
	root := trustedTempRoot(t)
	target := localWorkspaceTestPath(root, destroyWorkspaceVolumeID, destroyWorkspaceSandboxID)
	sibling := localWorkspaceTestPath(root, destroyWorkspaceVolumeID, destroyWorkspaceSiblingID)
	volumeSentinel := filepath.Join(root, volumeMountPrefix+destroyWorkspaceVolumeID, "volume-sentinel")

	mustWriteTestFile(t, filepath.Join(target, "target.txt"))
	mustWriteTestFile(t, filepath.Join(sibling, "sibling.txt"))
	mustWriteTestFile(t, volumeSentinel)

	outcome, err := removeLocalWorkspace(
		root,
		destroyWorkspaceSandboxID,
		destroyWorkspaceVolumeID,
		"sandboxes/"+destroyWorkspaceSandboxID+"/workspace",
		nil,
	)
	if err != nil {
		t.Fatalf("remove exact workspace: %v", err)
	}
	if outcome != localWorkspaceRemoved {
		t.Fatalf("unexpected outcome: %q", outcome)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("target workspace still exists or returned unexpected error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sibling, "sibling.txt")); err != nil {
		t.Fatalf("sibling workspace was changed: %v", err)
	}
	if _, err := os.Stat(volumeSentinel); err != nil {
		t.Fatalf("shared volume root was changed: %v", err)
	}
}

func TestRemoveLocalWorkspaceIsIdempotentWhenExactSliceIsAbsent(t *testing.T) {
	root := trustedTempRoot(t)
	mustWriteTestFile(t, filepath.Join(root, volumeMountPrefix+destroyWorkspaceVolumeID, "volume-sentinel"))

	outcome, err := removeLocalWorkspace(
		root,
		destroyWorkspaceSandboxID,
		destroyWorkspaceVolumeID,
		"sandboxes/"+destroyWorkspaceSandboxID+"/workspace",
		nil,
	)
	if err != nil {
		t.Fatalf("replay absent workspace removal: %v", err)
	}
	if outcome != localWorkspaceAlreadyAbsent {
		t.Fatalf("unexpected replay outcome: %q", outcome)
	}
}

func TestRemoveLocalWorkspaceRejectsIdentityAndMountConflicts(t *testing.T) {
	root := trustedTempRoot(t)
	target := localWorkspaceTestPath(root, destroyWorkspaceVolumeID, destroyWorkspaceSandboxID)
	mustWriteTestFile(t, filepath.Join(target, "target.txt"))

	tests := []struct {
		name         string
		subpath      string
		activeMounts []string
	}{
		{
			name:    "another sandbox subpath",
			subpath: "sandboxes/" + destroyWorkspaceSiblingID + "/workspace",
		},
		{
			name:         "exact workspace is mounted",
			subpath:      "sandboxes/" + destroyWorkspaceSandboxID + "/workspace",
			activeMounts: []string{target},
		},
		{
			name:         "workspace descendant is mounted",
			subpath:      "sandboxes/" + destroyWorkspaceSandboxID + "/workspace",
			activeMounts: []string{filepath.Join(target, "nested")},
		},
		{
			name:         "workspace ancestor is mounted",
			subpath:      "sandboxes/" + destroyWorkspaceSandboxID + "/workspace",
			activeMounts: []string{filepath.Dir(target)},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := removeLocalWorkspace(
				root,
				destroyWorkspaceSandboxID,
				destroyWorkspaceVolumeID,
				test.subpath,
				test.activeMounts,
			); err == nil {
				t.Fatal("expected fail-closed workspace removal")
			}
			if _, err := os.Stat(filepath.Join(target, "target.txt")); err != nil {
				t.Fatalf("target changed after rejected request: %v", err)
			}
		})
	}
}

func TestRemoveLocalWorkspaceRejectsSymlinkAncestor(t *testing.T) {
	root := trustedTempRoot(t)
	outside := trustedTempRoot(t)
	volumeRoot := filepath.Join(root, volumeMountPrefix+destroyWorkspaceVolumeID)
	if err := os.MkdirAll(volumeRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(volumeRoot, "sandboxes")); err != nil {
		t.Fatal(err)
	}

	if _, err := removeLocalWorkspace(
		root,
		destroyWorkspaceSandboxID,
		destroyWorkspaceVolumeID,
		"sandboxes/"+destroyWorkspaceSandboxID+"/workspace",
		nil,
	); err == nil {
		t.Fatal("expected symlink ancestor rejection")
	}
}

func TestDestroyLocalWorkspaceRejectsExistingSandboxCompute(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1.51/containers/"+destroyWorkspaceSandboxID+"/json" {
			http.NotFound(w, request)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Id":"`+destroyWorkspaceSandboxID+`","State":{"Status":"exited"}}`)
	}))
	t.Cleanup(server.Close)
	apiClient, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(server.URL),
		dockerclient.WithHTTPClient(server.Client()),
		dockerclient.WithVersion("1.51"),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = apiClient.Close() })
	client := &DockerClient{apiClient: apiClient, localVolumeRoot: trustedTempRoot(t)}

	if _, err := client.DestroyLocalWorkspace(
		context.Background(),
		destroyWorkspaceSandboxID,
		destroyWorkspaceVolumeID,
		"sandboxes/"+destroyWorkspaceSandboxID+"/workspace",
	); err == nil {
		t.Fatal("expected existing sandbox compute rejection")
	}
}

func TestValidateLocalWorkspaceForRecoveryRequiresExactNonEmptySlice(t *testing.T) {
	root := trustedTempRoot(t)
	target := localWorkspaceTestPath(root, destroyWorkspaceVolumeID, destroyWorkspaceSandboxID)
	mustWriteTestFile(t, filepath.Join(target, "restored.txt"))

	if err := validateLocalWorkspaceForRecovery(
		root,
		destroyWorkspaceSandboxID,
		destroyWorkspaceVolumeID,
		"sandboxes/"+destroyWorkspaceSandboxID+"/workspace",
		nil,
	); err != nil {
		t.Fatalf("validate restored workspace: %v", err)
	}

	if err := validateLocalWorkspaceForRecovery(
		root,
		destroyWorkspaceSandboxID,
		destroyWorkspaceVolumeID,
		"sandboxes/"+destroyWorkspaceSiblingID+"/workspace",
		nil,
	); err == nil {
		t.Fatal("expected another sandbox subpath rejection")
	}
	if err := validateLocalWorkspaceForRecovery(
		root,
		destroyWorkspaceSandboxID,
		destroyWorkspaceVolumeID,
		"sandboxes/"+destroyWorkspaceSandboxID+"/workspace",
		[]string{target},
	); err == nil {
		t.Fatal("expected mounted replacement rejection")
	}
}

func TestValidateLocalWorkspaceForRecoveryRejectsEmptySlice(t *testing.T) {
	root := trustedTempRoot(t)
	target := localWorkspaceTestPath(root, destroyWorkspaceVolumeID, destroyWorkspaceSandboxID)
	if err := os.MkdirAll(target, 0o750); err != nil {
		t.Fatal(err)
	}

	if err := validateLocalWorkspaceForRecovery(
		root,
		destroyWorkspaceSandboxID,
		destroyWorkspaceVolumeID,
		"sandboxes/"+destroyWorkspaceSandboxID+"/workspace",
		nil,
	); err == nil {
		t.Fatal("expected empty replacement rejection")
	}
}

func TestProbeLocalWorkspaceMissingOrEmptyDistinguishesPlaceholderFromData(t *testing.T) {
	root := trustedTempRoot(t)
	subpath := "sandboxes/" + destroyWorkspaceSandboxID + "/workspace"
	missing, err := probeLocalWorkspaceMissingOrEmpty(
		root,
		destroyWorkspaceSandboxID,
		destroyWorkspaceVolumeID,
		subpath,
		nil,
	)
	if err != nil || !missing {
		t.Fatalf("expected missing original workspace, missing=%t err=%v", missing, err)
	}

	workspace := localWorkspaceTestPath(root, destroyWorkspaceVolumeID, destroyWorkspaceSandboxID)
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatal(err)
	}
	missing, err = probeLocalWorkspaceMissingOrEmpty(root, destroyWorkspaceSandboxID, destroyWorkspaceVolumeID, subpath, nil)
	if err != nil || !missing {
		t.Fatalf("expected empty placeholder to permit recovery, missing=%t err=%v", missing, err)
	}
	if _, err := os.Stat(workspace); err != nil {
		t.Fatalf("recovery probe changed the original directory: %v", err)
	}
	if _, err := probeLocalWorkspaceMissingOrEmpty(root, destroyWorkspaceSandboxID, destroyWorkspaceVolumeID, subpath, []string{workspace}); err == nil {
		t.Fatal("expected mounted empty placeholder to be rejected")
	}
	mustWriteTestFile(t, filepath.Join(workspace, "live.txt"))
	missing, err = probeLocalWorkspaceMissingOrEmpty(
		root,
		destroyWorkspaceSandboxID,
		destroyWorkspaceVolumeID,
		subpath,
		nil,
	)
	if err != nil || missing {
		t.Fatalf("expected available original workspace, missing=%t err=%v", missing, err)
	}
}

func trustedTempRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func localWorkspaceTestPath(root, volumeID, sandboxID string) string {
	return filepath.Join(root, volumeMountPrefix+volumeID, "sandboxes", sandboxID, "workspace")
}

func mustWriteTestFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("preserve exact identity"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestIsSafeOrphanRecoveryContainerSafetyBoundary(t *testing.T) {
	root := trustedTempRoot(t)
	origPath := localWorkspaceTestPath(root, destroyWorkspaceVolumeID, destroyWorkspaceSandboxID)
	replPath := localWorkspaceTestPath(root, recoveryReplacementVolumeID, destroyWorkspaceSandboxID)
	priorReplPath := localWorkspaceTestPath(root, recoveryPriorVolumeID, destroyWorkspaceSandboxID)
	siblingPath := localWorkspaceTestPath(root, recoveryReplacementVolumeID, destroyWorkspaceSiblingID)

	makeContainer := func(labels map[string]string, mounts []container.MountPoint) *container.InspectResponse {
		return &container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{
				ID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			},
			Config: &container.Config{Labels: labels},
			Mounts: mounts,
		}
	}

	replMounts := []container.MountPoint{
		{Type: mount.TypeBind, Source: "/usr/local/bin/daytona-daemon", Destination: "/usr/local/bin/daytona-daemon"},
		{Type: mount.TypeBind, Source: replPath, Destination: "/workspace"},
		{Type: mount.TypeBind, Source: replPath, Destination: "/config"},
	}
	priorReplMounts := []container.MountPoint{
		{Type: mount.TypeBind, Source: priorReplPath, Destination: "/workspace"},
		{Type: mount.TypeBind, Source: priorReplPath, Destination: "/config"},
	}
	origMounts := []container.MountPoint{
		{Type: mount.TypeBind, Source: origPath, Destination: "/workspace"},
		{Type: mount.TypeBind, Source: origPath, Destination: "/config"},
	}

	tests := []struct {
		name         string
		inspected    *container.InspectResponse
		sandboxState string
		want         bool
	}{
		{
			name:         "destroyed state allows labeled orphan mounting replacement volume",
			inspected:    makeContainer(map[string]string{recoveryOperationIDLabel: recoveryOtherOperationID}, replMounts),
			sandboxState: "destroyed",
			want:         true,
		},
		{
			name:         "destroyed state allows pre-patch unlabeled orphan mounting prior replacement volume",
			inspected:    makeContainer(nil, priorReplMounts),
			sandboxState: "destroyed",
			want:         true,
		},
		{
			name:         "stopped state rejects even a labeled container mounting replacement volume",
			inspected:    makeContainer(map[string]string{recoveryOperationIDLabel: recoveryOtherOperationID}, replMounts),
			sandboxState: "stopped",
			want:         false,
		},
		{
			name:         "destroyed state rejects container mounting original workspace",
			inspected:    makeContainer(map[string]string{recoveryOperationIDLabel: recoveryOtherOperationID}, origMounts),
			sandboxState: "destroyed",
			want:         false,
		},
		{
			name: "destroyed state rejects container mounting another sandbox workspace",
			inspected: makeContainer(nil, []container.MountPoint{
				{Type: mount.TypeBind, Source: siblingPath, Destination: "/workspace"},
			}),
			sandboxState: "destroyed",
			want:         false,
		},
		{
			name: "destroyed state rejects container without local workspace bind mount",
			inspected: makeContainer(nil, []container.MountPoint{
				{Type: mount.TypeBind, Source: "/usr/local/bin/daytona-daemon", Destination: "/usr/local/bin/daytona-daemon"},
			}),
			sandboxState: "destroyed",
			want:         false,
		},
		{
			name: "destroyed state rejects non-bind volume mount",
			inspected: makeContainer(nil, []container.MountPoint{
				{Type: mount.TypeVolume, Source: replPath, Destination: "/workspace"},
			}),
			sandboxState: "destroyed",
			want:         false,
		},
		{
			name:         "legacy empty state allows labeled orphan on exact replacement volume",
			inspected:    makeContainer(map[string]string{recoveryOperationIDLabel: recoveryOtherOperationID}, replMounts),
			sandboxState: "",
			want:         true,
		},
		{
			name:         "legacy empty state rejects unlabeled container",
			inspected:    makeContainer(nil, replMounts),
			sandboxState: "",
			want:         false,
		},
		{
			name:         "legacy empty state rejects labeled container on different volume",
			inspected:    makeContainer(map[string]string{recoveryOperationIDLabel: recoveryOtherOperationID}, priorReplMounts),
			sandboxState: "",
			want:         false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := isSafeOrphanRecoveryContainer(
				tc.inspected,
				root,
				destroyWorkspaceSandboxID,
				destroyWorkspaceVolumeID,
				recoveryReplacementVolumeID,
				tc.sandboxState,
			)
			if got != tc.want {
				t.Fatalf("isSafeOrphanRecoveryContainer() = %t, want %t", got, tc.want)
			}
		})
	}
}

func newRecoverySandboxDTO(sandboxID, volumeID string, skipStart bool) dto.CreateSandboxDTO {
	subpath := "sandboxes/" + sandboxID + "/workspace"
	var skipStartPtr *bool
	if skipStart {
		v := true
		skipStartPtr = &v
	}
	return dto.CreateSandboxDTO{
		Id:           sandboxID,
		Name:         "recovered-sandbox",
		UserId:       "22222222-2222-4222-8222-222222222222",
		Snapshot:     "sandbox:v1",
		OsUser:       "daytona",
		CpuQuota:     2,
		MemoryQuota:  4,
		StorageQuota: 20,
		SkipStart:    skipStartPtr,
		Volumes: []dto.VolumeDTO{
			{VolumeId: volumeID, MountPath: "/workspace", Subpath: &subpath, Backend: localVolumeBackend},
			{VolumeId: volumeID, MountPath: "/config", Subpath: &subpath, Backend: localVolumeBackend},
		},
	}
}

func TestRecoverLocalWorkspaceRemovesOrphanAndPreservesWorkspaceData(t *testing.T) {
	requireTestRunnerConfig(t)
	root := trustedTempRoot(t)
	replPath := localWorkspaceTestPath(root, recoveryReplacementVolumeID, destroyWorkspaceSandboxID)
	restoredFile := filepath.Join(replPath, "restored.txt")
	mustWriteTestFile(t, restoredFile)

	orphanID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	createdID := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	var (
		mu             sync.Mutex
		orphanPresent  = true
		removedTarget  string
		removedForce   string
		removedVolumes string
		capturedLabels map[string]string
		events         []string
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/containers/"+destroyWorkspaceSandboxID+"/json":
			if !orphanPresent {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":    orphanID,
				"State": map[string]any{"Status": "running", "Running": true, "ExitCode": 0},
				"Config": map[string]any{
					"Labels": map[string]string{recoveryOperationIDLabel: recoveryOtherOperationID},
				},
				"Mounts": []map[string]any{
					{"Type": "bind", "Source": replPath, "Destination": "/workspace"},
					{"Type": "bind", "Source": replPath, "Destination": "/config"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/containers/json":
			w.Header().Set("Content-Type", "application/json")
			items := []map[string]any{}
			if orphanPresent {
				items = append(items, map[string]any{
					"Id":    orphanID,
					"Names": []string{"/" + destroyWorkspaceSandboxID},
					"Mounts": []map[string]any{
						{"Type": "bind", "Source": replPath, "Destination": "/workspace"},
					},
				})
			}
			_ = json.NewEncoder(w).Encode(items)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1.51/containers/"):
			removedTarget = strings.TrimPrefix(r.URL.Path, "/v1.51/containers/")
			removedForce = r.URL.Query().Get("force")
			removedVolumes = r.URL.Query().Get("v")
			events = append(events, "delete:"+removedTarget)
			if removedTarget == orphanID {
				orphanPresent = false
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/images/sandbox:v1/json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":           "sha256:test",
				"Architecture": "amd64",
				"Config": map[string]any{
					"WorkingDir": "/home/daytona",
					"Entrypoint": []string{"/bin/sleep"},
					"Cmd":        []string{"infinity"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1.51/containers/create":
			var body struct {
				Labels map[string]string `json:"Labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			capturedLabels = body.Labels
			events = append(events, "create")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": createdID, "Warnings": []string{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	apiClient, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(server.URL),
		dockerclient.WithHTTPClient(server.Client()),
		dockerclient.WithVersion("1.51"),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = apiClient.Close() })

	client := &DockerClient{
		apiClient:                  apiClient,
		pullTracker:                &common.Tracker[string]{},
		logger:                     slog.New(slog.NewTextHandler(io.Discard, nil)),
		localVolumeRoot:            root,
		daemonPath:                 "/usr/local/bin/daytona-daemon",
		resourceLimitsDisabled:     true,
		interSandboxNetworkEnabled: true,
	}

	subpath := "sandboxes/" + destroyWorkspaceSandboxID + "/workspace"
	gotID, _, err := client.RecoverLocalWorkspace(
		context.Background(),
		newRecoverySandboxDTO(destroyWorkspaceSandboxID, recoveryReplacementVolumeID, true),
		destroyWorkspaceVolumeID,
		subpath,
		RecoverLocalWorkspaceOptions{
			OperationID:  recoveryOperationID,
			SandboxState: "destroyed",
			ConfirmActive: func(context.Context) error {
				mu.Lock()
				events = append(events, "confirm")
				mu.Unlock()
				return nil
			},
		},
	)
	if err != nil {
		t.Fatalf("RecoverLocalWorkspace() unexpected error: %v", err)
	}
	if gotID != createdID {
		t.Fatalf("RecoverLocalWorkspace() containerID = %q, want %q", gotID, createdID)
	}
	mu.Lock()
	defer mu.Unlock()
	if removedTarget != orphanID {
		t.Fatalf("expected immutable orphan ID %q to be deleted, got %q", orphanID, removedTarget)
	}
	if removedForce != "1" || removedVolumes == "1" {
		t.Fatalf("expected force=1 and RemoveVolumes=false, got force=%q v=%q", removedForce, removedVolumes)
	}
	if capturedLabels[recoveryOperationIDLabel] != recoveryOperationID {
		t.Fatalf("expected label %s=%q, got %q", recoveryOperationIDLabel, recoveryOperationID, capturedLabels[recoveryOperationIDLabel])
	}
	wantEvents := []string{"confirm", "delete:" + orphanID, "create"}
	if strings.Join(events, ",") != strings.Join(wantEvents, ",") {
		t.Fatalf("event order = %v, want %v", events, wantEvents)
	}
	if _, err := os.Stat(restoredFile); err != nil {
		t.Fatalf("restored workspace file was modified or removed: %v", err)
	}
}

func TestRecoverLocalWorkspaceAbortsBeforeOrphanRemovalWhenConfirmActiveFails(t *testing.T) {
	root := trustedTempRoot(t)
	replPath := localWorkspaceTestPath(root, recoveryReplacementVolumeID, destroyWorkspaceSandboxID)
	mustWriteTestFile(t, filepath.Join(replPath, "restored.txt"))
	orphanID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	var (
		mu           sync.Mutex
		deleteCalled bool
		createCalled bool
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/containers/"+destroyWorkspaceSandboxID+"/json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":     orphanID,
				"State":  map[string]any{"Status": "running", "Running": true},
				"Config": map[string]any{"Labels": map[string]string{recoveryOperationIDLabel: recoveryOtherOperationID}},
				"Mounts": []map[string]any{
					{"Type": "bind", "Source": replPath, "Destination": "/workspace"},
					{"Type": "bind", "Source": replPath, "Destination": "/config"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/containers/json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"Id":     orphanID,
				"Mounts": []map[string]any{{"Type": "bind", "Source": replPath, "Destination": "/workspace"}},
			}})
		case r.Method == http.MethodDelete:
			deleteCalled = true
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.51/containers/create":
			createCalled = true
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	apiClient, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(server.URL),
		dockerclient.WithHTTPClient(server.Client()),
		dockerclient.WithVersion("1.51"),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = apiClient.Close() })
	client := &DockerClient{apiClient: apiClient, localVolumeRoot: root}

	subpath := "sandboxes/" + destroyWorkspaceSandboxID + "/workspace"
	_, _, err = client.RecoverLocalWorkspace(
		context.Background(),
		newRecoverySandboxDTO(destroyWorkspaceSandboxID, recoveryReplacementVolumeID, true),
		destroyWorkspaceVolumeID,
		subpath,
		RecoverLocalWorkspaceOptions{
			OperationID:  recoveryOperationID,
			SandboxState: "destroyed",
			ConfirmActive: func(context.Context) error {
				return errors.New("recovery job is no longer IN_PROGRESS")
			},
		},
	)
	if err == nil {
		t.Fatal("expected stale job rejection")
	}
	mu.Lock()
	defer mu.Unlock()
	if deleteCalled || createCalled {
		t.Fatalf("stale job must not mutate Docker: deleteCalled=%t createCalled=%t", deleteCalled, createCalled)
	}
}

func TestRecoverLocalWorkspaceRejectsOrphanBeforeMutationWhenOriginalWorkspaceExists(t *testing.T) {
	root := trustedTempRoot(t)
	origPath := localWorkspaceTestPath(root, destroyWorkspaceVolumeID, destroyWorkspaceSandboxID)
	replPath := localWorkspaceTestPath(root, recoveryReplacementVolumeID, destroyWorkspaceSandboxID)
	mustWriteTestFile(t, filepath.Join(origPath, "live.txt"))
	mustWriteTestFile(t, filepath.Join(replPath, "restored.txt"))
	orphanID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	var (
		mu           sync.Mutex
		deleteCalled bool
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/containers/"+destroyWorkspaceSandboxID+"/json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":     orphanID,
				"State":  map[string]any{"Status": "running", "Running": true},
				"Config": map[string]any{"Labels": map[string]string{recoveryOperationIDLabel: recoveryOtherOperationID}},
				"Mounts": []map[string]any{
					{"Type": "bind", "Source": replPath, "Destination": "/workspace"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/containers/json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"Id":     orphanID,
				"Mounts": []map[string]any{{"Type": "bind", "Source": replPath, "Destination": "/workspace"}},
			}})
		case r.Method == http.MethodDelete:
			deleteCalled = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	apiClient, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(server.URL),
		dockerclient.WithHTTPClient(server.Client()),
		dockerclient.WithVersion("1.51"),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = apiClient.Close() })
	client := &DockerClient{apiClient: apiClient, localVolumeRoot: root}

	subpath := "sandboxes/" + destroyWorkspaceSandboxID + "/workspace"
	_, _, err = client.RecoverLocalWorkspace(
		context.Background(),
		newRecoverySandboxDTO(destroyWorkspaceSandboxID, recoveryReplacementVolumeID, true),
		destroyWorkspaceVolumeID,
		subpath,
		RecoverLocalWorkspaceOptions{OperationID: recoveryOperationID, SandboxState: "destroyed"},
	)
	if err == nil || !strings.Contains(err.Error(), "original local workspace is still available") {
		t.Fatalf("expected original workspace available error, got: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if deleteCalled {
		t.Fatal("orphan container must not be removed when original workspace validation fails")
	}
}

func TestRecoverLocalWorkspaceCleansUpHalfCreatedContainerOnStartFailure(t *testing.T) {
	requireTestRunnerConfig(t)
	root := trustedTempRoot(t)
	replPath := localWorkspaceTestPath(root, recoveryReplacementVolumeID, destroyWorkspaceSandboxID)
	restoredFile := filepath.Join(replPath, "restored.txt")
	mustWriteTestFile(t, restoredFile)

	createdID := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	var (
		mu             sync.Mutex
		created        bool
		capturedLabels map[string]string
		removedTarget  string
		removedForce   string
		removedVolumes string
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/containers/"+destroyWorkspaceSandboxID+"/json":
			if !created {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":    createdID,
				"State": map[string]any{"Status": "created", "Running": false, "ExitCode": 0},
				"Config": map[string]any{
					"Labels":     capturedLabels,
					"Entrypoint": []string{"/usr/local/bin/daytona-daemon"},
				},
				"Mounts": []map[string]any{
					{"Type": "bind", "Source": replPath, "Destination": "/workspace"},
					{"Type": "bind", "Source": replPath, "Destination": "/config"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/containers/json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[]`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/images/sandbox:v1/json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":           "sha256:test",
				"Architecture": "amd64",
				"Config": map[string]any{
					"WorkingDir": "/home/daytona",
					"Entrypoint": []string{"/bin/sleep"},
					"Cmd":        []string{"infinity"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1.51/containers/create":
			var body struct {
				Labels map[string]string `json:"Labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			capturedLabels = body.Labels
			created = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": createdID, "Warnings": []string{}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1.51/containers/"+destroyWorkspaceSandboxID+"/start":
			http.Error(w, "simulated container start failure", http.StatusInternalServerError)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1.51/containers/"):
			removedTarget = strings.TrimPrefix(r.URL.Path, "/v1.51/containers/")
			removedForce = r.URL.Query().Get("force")
			removedVolumes = r.URL.Query().Get("v")
			created = false
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	apiClient, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(server.URL),
		dockerclient.WithHTTPClient(server.Client()),
		dockerclient.WithVersion("1.51"),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = apiClient.Close() })

	client := &DockerClient{
		apiClient:                  apiClient,
		pullTracker:                &common.Tracker[string]{},
		logger:                     slog.New(slog.NewTextHandler(io.Discard, nil)),
		localVolumeRoot:            root,
		daemonPath:                 "/usr/local/bin/daytona-daemon",
		resourceLimitsDisabled:     true,
		interSandboxNetworkEnabled: true,
		sandboxStartTimeoutSec:     1,
	}

	subpath := "sandboxes/" + destroyWorkspaceSandboxID + "/workspace"
	_, _, err = client.RecoverLocalWorkspace(
		context.Background(),
		newRecoverySandboxDTO(destroyWorkspaceSandboxID, recoveryReplacementVolumeID, false),
		destroyWorkspaceVolumeID,
		subpath,
		RecoverLocalWorkspaceOptions{OperationID: recoveryOperationID, SandboxState: "destroyed"},
	)
	if err == nil {
		t.Fatal("expected start failure error")
	}
	mu.Lock()
	defer mu.Unlock()
	if removedTarget != createdID {
		t.Fatalf("expected half-created container %q to be removed, got %q", createdID, removedTarget)
	}
	if removedForce != "1" || removedVolumes == "1" {
		t.Fatalf("expected force=1 and RemoveVolumes=false, got force=%q v=%q", removedForce, removedVolumes)
	}
	if _, err := os.Stat(restoredFile); err != nil {
		t.Fatalf("restored workspace file must remain untouched: %v", err)
	}
}

func TestCleanupUncommittedRecoveryContainerChecksExactIdentity(t *testing.T) {
	createdID := "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	newerID := "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

	tests := []struct {
		name           string
		inspectID      string
		inspectLabel   string
		expectedID     string
		expectedOpID   string
		wantDeleteCall bool
	}{
		{
			name:           "removes container matching exact ID and recovery operation label",
			inspectID:      createdID,
			inspectLabel:   recoveryOperationID,
			expectedID:     createdID,
			expectedOpID:   recoveryOperationID,
			wantDeleteCall: true,
		},
		{
			name:           "skips removal when a newer container ID replaced the sandbox",
			inspectID:      newerID,
			inspectLabel:   recoveryOperationID,
			expectedID:     createdID,
			expectedOpID:   recoveryOperationID,
			wantDeleteCall: false,
		},
		{
			name:           "skips removal when container belongs to another recovery operation",
			inspectID:      createdID,
			inspectLabel:   recoveryOtherOperationID,
			expectedID:     createdID,
			expectedOpID:   recoveryOperationID,
			wantDeleteCall: false,
		},
		{
			name:           "skips removal when container has no recovery operation label",
			inspectID:      createdID,
			inspectLabel:   "",
			expectedID:     createdID,
			expectedOpID:   recoveryOperationID,
			wantDeleteCall: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu             sync.Mutex
				deleteCalled   bool
				deletedID      string
				deletedVolumes string
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1.51/containers/"+destroyWorkspaceSandboxID+"/json":
					labels := map[string]string{}
					if tc.inspectLabel != "" {
						labels[recoveryOperationIDLabel] = tc.inspectLabel
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"Id":     tc.inspectID,
						"Config": map[string]any{"Labels": labels},
					})
				case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1.51/containers/"):
					deleteCalled = true
					deletedID = strings.TrimPrefix(r.URL.Path, "/v1.51/containers/")
					deletedVolumes = r.URL.Query().Get("v")
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			apiClient, err := dockerclient.NewClientWithOpts(
				dockerclient.WithHost(server.URL),
				dockerclient.WithHTTPClient(server.Client()),
				dockerclient.WithVersion("1.51"),
			)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = apiClient.Close() })
			client := &DockerClient{apiClient: apiClient}

			if err := client.CleanupUncommittedRecoveryContainer(
				context.Background(),
				destroyWorkspaceSandboxID,
				tc.expectedID,
				tc.expectedOpID,
			); err != nil {
				t.Fatalf("CleanupUncommittedRecoveryContainer() unexpected error: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if deleteCalled != tc.wantDeleteCall {
				t.Fatalf("deleteCalled = %t, want %t", deleteCalled, tc.wantDeleteCall)
			}
			if tc.wantDeleteCall {
				if deletedID != tc.expectedID {
					t.Fatalf("deleted container ID = %q, want %q", deletedID, tc.expectedID)
				}
				if deletedVolumes == "1" {
					t.Fatal("RemoveVolumes must be false")
				}
			}
		})
	}
}
