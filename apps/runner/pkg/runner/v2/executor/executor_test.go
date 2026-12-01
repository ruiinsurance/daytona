// Copyright 2025 Daytona Platforms Inc.
// SPDX-License-Identifier: AGPL-3.0

package executor

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	apiclient "github.com/daytonaio/daytona/libs/api-client-go"
	runnerconfig "github.com/daytonaio/runner/cmd/runner/config"
	"github.com/daytonaio/runner/pkg/api/dto"
	"github.com/daytonaio/runner/pkg/docker"
	dockerclient "github.com/docker/docker/client"
)

const (
	testRecoveryJobID         = "01010101-0101-4101-8101-010101010101"
	testRecoverySandboxID     = "11111111-1111-4111-8111-111111111111"
	testRecoveryOwnerRunnerID = "22222222-2222-4222-8222-222222222222"
	testRecoveryOrigVolumeID  = "33333333-3333-4333-8333-333333333333"
	testRecoveryReplVolumeID  = "44444444-4444-4444-8444-444444444444"
	testRecoveryOperationID   = "55555555-5555-4555-8555-555555555555"
	testRecoveryNewerOpID     = "66666666-6666-4666-8666-666666666666"
)

var initExecutorTestRunnerConfig sync.Once

func requireExecutorTestRunnerConfig(t *testing.T) {
	t.Helper()

	initExecutorTestRunnerConfig.Do(func() {
		t.Setenv("ENVIRONMENT", "development")
		t.Setenv("DAYTONA_API_URL", "http://api.test")
		t.Setenv("DAYTONA_RUNNER_TOKEN", "test-token")
		t.Setenv("RUNNER_DOMAIN", "runner.test")
		if _, err := runnerconfig.GetConfig(); err != nil {
			t.Fatalf("initialize Runner config: %v", err)
		}
	})
}

func executorTrustedTempRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func newTestRecoveryJob(t *testing.T, sandboxID, operationID string) *apiclient.Job {
	t.Helper()

	subpath := "sandboxes/" + sandboxID + "/workspace"
	skipStart := true
	payloadBytes, err := json.Marshal(RecoverSandboxWorkspacePayload{
		OperationID:           operationID,
		OwnerRunnerID:         testRecoveryOwnerRunnerID,
		OriginalVolumeID:      testRecoveryOrigVolumeID,
		OriginalVolumeSubpath: subpath,
		SandboxState:          "destroyed",
		Sandbox: dto.CreateSandboxDTO{
			Id:           sandboxID,
			Name:         "recovered-sandbox",
			UserId:       "77777777-7777-4777-8777-777777777777",
			Snapshot:     "sandbox:v1",
			OsUser:       "daytona",
			CpuQuota:     2,
			MemoryQuota:  4,
			StorageQuota: 20,
			SkipStart:    &skipStart,
			Volumes: []dto.VolumeDTO{
				{VolumeId: testRecoveryReplVolumeID, MountPath: "/workspace", Subpath: &subpath, Backend: "local"},
				{VolumeId: testRecoveryReplVolumeID, MountPath: "/config", Subpath: &subpath, Backend: "local"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	payloadStr := string(payloadBytes)
	job := apiclient.NewJob(
		testRecoveryJobID,
		apiclient.JOBTYPE_RECOVER_SANDBOX_WORKSPACE,
		apiclient.JOBSTATUS_IN_PROGRESS,
		"SANDBOX",
		sandboxID,
		"2026-12-01T00:00:00Z",
	)
	job.Payload = &payloadStr
	return job
}

func newTestAPIClient(server *httptest.Server) *apiclient.APIClient {
	cfg := apiclient.NewConfiguration()
	cfg.Servers = apiclient.ServerConfigurations{{URL: server.URL}}
	cfg.HTTPClient = server.Client()
	return apiclient.NewAPIClient(cfg)
}

func TestExecuteRecoverSandboxWorkspaceCleansUpUncommittedContainerOn409Conflict(t *testing.T) {
	requireExecutorTestRunnerConfig(t)
	root := executorTrustedTempRoot(t)
	replWorkspace := filepath.Join(root, "daytona-volume-"+testRecoveryReplVolumeID, "sandboxes", testRecoverySandboxID, "workspace")
	if err := os.MkdirAll(replWorkspace, 0o750); err != nil {
		t.Fatal(err)
	}
	restoredFile := filepath.Join(replWorkspace, "restored.txt")
	if err := os.WriteFile(restoredFile, []byte("keep-data"), 0o600); err != nil {
		t.Fatal(err)
	}

	createdID := "1111111111111111111111111111111111111111111111111111111111111111"

	var (
		mu             sync.Mutex
		created        bool
		capturedLabels map[string]string
		deletedID      string
		deletedForce   string
		deletedVolumes string
		statusPosts    int
	)

	dockerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"DriverStatus":[]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/containers/"+testRecoverySandboxID+"/json":
			if !created {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":     createdID,
				"State":  map[string]any{"Status": "created", "Running": false},
				"Config": map[string]any{"Labels": capturedLabels},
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
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1.51/containers/"):
			deletedID = strings.TrimPrefix(r.URL.Path, "/v1.51/containers/")
			deletedForce = r.URL.Query().Get("force")
			deletedVolumes = r.URL.Query().Get("v")
			created = false
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(dockerServer.Close)

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/jobs/"+testRecoveryJobID:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           testRecoveryJobID,
				"type":         string(apiclient.JOBTYPE_RECOVER_SANDBOX_WORKSPACE),
				"status":       string(apiclient.JOBSTATUS_IN_PROGRESS),
				"resourceType": "SANDBOX",
				"resourceId":   testRecoverySandboxID,
				"createdAt":    "2026-12-01T00:00:00Z",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/jobs/"+testRecoveryJobID+"/status":
			statusPosts++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"message":"Invalid job status transition from FAILED to COMPLETED"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(apiServer.Close)

	dockerAPI, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(dockerServer.URL),
		dockerclient.WithHTTPClient(dockerServer.Client()),
		dockerclient.WithVersion("1.51"),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dockerAPI.Close() })

	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dockerClient, err := docker.NewDockerClient(context.Background(), docker.DockerClientConfig{
		ApiClient:                  dockerAPI,
		Logger:                     discardLogger,
		LocalVolumeRoot:            root,
		DaemonPath:                 "/usr/local/bin/daytona-daemon",
		ResourceLimitsDisabled:     true,
		InterSandboxNetworkEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	exec := &Executor{
		log:    discardLogger,
		client: newTestAPIClient(apiServer),
		docker: dockerClient,
	}

	exec.Execute(context.Background(), newTestRecoveryJob(t, testRecoverySandboxID, testRecoveryOperationID))

	mu.Lock()
	defer mu.Unlock()
	if statusPosts != 1 {
		t.Fatalf("expected exactly 1 non-retryable status POST on 409, got %d", statusPosts)
	}
	if deletedID != createdID {
		t.Fatalf("expected uncommitted container %q to be removed on 409, got %q", createdID, deletedID)
	}
	if deletedForce != "1" || deletedVolumes == "1" {
		t.Fatalf("expected force=1 and RemoveVolumes=false, got force=%q v=%q", deletedForce, deletedVolumes)
	}
	if _, err := os.Stat(restoredFile); err != nil {
		t.Fatalf("host /workspace data must never be touched on 409 cleanup: %v", err)
	}
}

func TestExecuteRecoverSandboxWorkspace409DoesNotDeleteNewerReplacementContainer(t *testing.T) {
	requireExecutorTestRunnerConfig(t)
	root := executorTrustedTempRoot(t)
	replWorkspace := filepath.Join(root, "daytona-volume-"+testRecoveryReplVolumeID, "sandboxes", testRecoverySandboxID, "workspace")
	if err := os.MkdirAll(replWorkspace, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replWorkspace, "restored.txt"), []byte("keep-data"), 0o600); err != nil {
		t.Fatal(err)
	}

	createdID := "1111111111111111111111111111111111111111111111111111111111111111"
	newerID := "2222222222222222222222222222222222222222222222222222222222222222"

	var (
		mu           sync.Mutex
		replaced     bool
		deleteCalled bool
	)

	dockerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"DriverStatus":[]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.51/containers/"+testRecoverySandboxID+"/json":
			if !replaced {
				http.NotFound(w, r)
				return
			}
			// Simulate a newer recovery operation already replacing the container
			// before the late 409 cleanup inspects Docker.
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":    newerID,
				"State": map[string]any{"Status": "running", "Running": true},
				"Config": map[string]any{
					"Labels": map[string]string{"daytona.recovery_operation_id": testRecoveryNewerOpID},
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
			replaced = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": createdID, "Warnings": []string{}})
		case r.Method == http.MethodDelete:
			deleteCalled = true
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(dockerServer.Close)

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/jobs/"+testRecoveryJobID:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           testRecoveryJobID,
				"type":         string(apiclient.JOBTYPE_RECOVER_SANDBOX_WORKSPACE),
				"status":       string(apiclient.JOBSTATUS_IN_PROGRESS),
				"resourceType": "SANDBOX",
				"resourceId":   testRecoverySandboxID,
				"createdAt":    "2026-12-01T00:00:00Z",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/jobs/"+testRecoveryJobID+"/status":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"message":"Invalid job status transition from FAILED to COMPLETED"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(apiServer.Close)

	dockerAPI, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(dockerServer.URL),
		dockerclient.WithHTTPClient(dockerServer.Client()),
		dockerclient.WithVersion("1.51"),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dockerAPI.Close() })

	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dockerClient, err := docker.NewDockerClient(context.Background(), docker.DockerClientConfig{
		ApiClient:                  dockerAPI,
		Logger:                     discardLogger,
		LocalVolumeRoot:            root,
		DaemonPath:                 "/usr/local/bin/daytona-daemon",
		ResourceLimitsDisabled:     true,
		InterSandboxNetworkEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	exec := &Executor{
		log:    discardLogger,
		client: newTestAPIClient(apiServer),
		docker: dockerClient,
	}

	exec.Execute(context.Background(), newTestRecoveryJob(t, testRecoverySandboxID, testRecoveryOperationID))

	mu.Lock()
	defer mu.Unlock()
	if deleteCalled {
		t.Fatal("late 409 cleanup must never remove a newer container with different ID/operationId")
	}
}

func TestExecuteRecoverSandboxWorkspaceAbortsWhenJobAlreadyFailed(t *testing.T) {
	requireExecutorTestRunnerConfig(t)
	root := executorTrustedTempRoot(t)

	var (
		mu               sync.Mutex
		dockerMutated    bool
		reportedStatus   string
		reportedErrorMsg string
	)

	dockerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		if r.Method == http.MethodGet && r.URL.Path == "/v1.51/info" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"DriverStatus":[]}`)
			return
		}
		dockerMutated = true
		http.NotFound(w, r)
	}))
	t.Cleanup(dockerServer.Close)

	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/jobs/"+testRecoveryJobID:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           testRecoveryJobID,
				"type":         string(apiclient.JOBTYPE_RECOVER_SANDBOX_WORKSPACE),
				"status":       string(apiclient.JOBSTATUS_FAILED),
				"resourceType": "SANDBOX",
				"resourceId":   testRecoverySandboxID,
				"createdAt":    "2026-12-01T00:00:00Z",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/jobs/"+testRecoveryJobID+"/status":
			var body struct {
				Status       string `json:"status"`
				ErrorMessage string `json:"errorMessage"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			reportedStatus = body.Status
			reportedErrorMsg = body.ErrorMessage
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           testRecoveryJobID,
				"type":         string(apiclient.JOBTYPE_RECOVER_SANDBOX_WORKSPACE),
				"status":       string(apiclient.JOBSTATUS_FAILED),
				"resourceType": "SANDBOX",
				"resourceId":   testRecoverySandboxID,
				"createdAt":    "2026-12-01T00:00:00Z",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(apiServer.Close)

	dockerAPI, err := dockerclient.NewClientWithOpts(
		dockerclient.WithHost(dockerServer.URL),
		dockerclient.WithHTTPClient(dockerServer.Client()),
		dockerclient.WithVersion("1.51"),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dockerAPI.Close() })

	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dockerClient, err := docker.NewDockerClient(context.Background(), docker.DockerClientConfig{
		ApiClient:                  dockerAPI,
		Logger:                     discardLogger,
		LocalVolumeRoot:            root,
		DaemonPath:                 "/usr/local/bin/daytona-daemon",
		ResourceLimitsDisabled:     true,
		InterSandboxNetworkEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	exec := &Executor{
		log:    discardLogger,
		client: newTestAPIClient(apiServer),
		docker: dockerClient,
	}

	exec.Execute(context.Background(), newTestRecoveryJob(t, testRecoverySandboxID, testRecoveryOperationID))

	mu.Lock()
	defer mu.Unlock()
	if dockerMutated {
		t.Fatal("already-failed recovery job must abort before inspecting or mutating Docker")
	}
	if reportedStatus != string(apiclient.JOBSTATUS_FAILED) {
		t.Fatalf("reportedStatus = %q, want FAILED", reportedStatus)
	}
	if !strings.Contains(reportedErrorMsg, "no longer IN_PROGRESS") {
		t.Fatalf("unexpected errorMessage: %q", reportedErrorMsg)
	}
}
