/*
 * Copyright 2025 Daytona Platforms Inc.
 * SPDX-License-Identifier: AGPL-3.0
 */

package executor

import (
	"context"
	"fmt"

	apiclient "github.com/daytonaio/daytona/libs/api-client-go"
	"github.com/daytonaio/runner/pkg/api/dto"
	"github.com/daytonaio/runner/pkg/common"
	"github.com/daytonaio/runner/pkg/docker"
	"github.com/google/uuid"
)

func (e *Executor) createSandbox(ctx context.Context, job *apiclient.Job) (any, error) {
	var createSandboxDto dto.CreateSandboxDTO
	err := e.parsePayload(job.Payload, &createSandboxDto)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	_, daemonVersion, err := e.docker.Create(ctx, createSandboxDto)
	if err != nil {
		common.ContainerOperationCount.WithLabelValues("create", string(common.PrometheusOperationStatusFailure)).Inc()
		return nil, common.FormatRecoverableError(err)
	}

	common.ContainerOperationCount.WithLabelValues("create", string(common.PrometheusOperationStatusSuccess)).Inc()

	return dto.StartSandboxResponse{
		DaemonVersion: daemonVersion,
	}, nil
}

func (e *Executor) startSandbox(ctx context.Context, job *apiclient.Job) (any, error) {
	var payload StartSandboxPayload
	err := e.parsePayload(job.Payload, &payload)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	_, daemonVersion, err := e.docker.Start(ctx, job.ResourceId, payload.AuthToken, payload.Metadata)
	if err != nil {
		return nil, common.FormatRecoverableError(err)
	}

	return dto.StartSandboxResponse{
		DaemonVersion: daemonVersion,
	}, nil
}

func (e *Executor) stopSandbox(ctx context.Context, job *apiclient.Job) (any, error) {
	var payload dto.StopSandboxDTO
	if job.Payload != nil {
		_ = e.parsePayload(job.Payload, &payload)
	}

	err := e.docker.Stop(ctx, job.ResourceId, payload.Force)
	if err != nil {
		return nil, common.FormatRecoverableError(err)
	}

	return nil, nil
}

func (e *Executor) destroySandbox(ctx context.Context, job *apiclient.Job) (any, error) {
	err := e.docker.Destroy(ctx, job.ResourceId)
	if err != nil {
		common.ContainerOperationCount.WithLabelValues("destroy", string(common.PrometheusOperationStatusFailure)).Inc()
		return nil, common.FormatRecoverableError(err)
	}

	common.ContainerOperationCount.WithLabelValues("destroy", string(common.PrometheusOperationStatusSuccess)).Inc()

	return nil, nil
}

func (e *Executor) destroySandboxWorkspace(ctx context.Context, job *apiclient.Job) (any, error) {
	var payload DestroySandboxWorkspacePayload
	if err := e.parsePayload(job.Payload, &payload); err != nil {
		return nil, fmt.Errorf("failed to unmarshal payload: %w", err)
	}
	if !canonicalV4UUID(payload.OperationID) || !canonicalV4UUID(payload.OwnerRunnerID) {
		return nil, fmt.Errorf("invalid workspace destruction identity")
	}

	outcome, err := e.docker.DestroyLocalWorkspace(
		ctx,
		job.GetResourceId(),
		payload.VolumeID,
		payload.Subpath,
	)
	if err != nil {
		return nil, common.FormatRecoverableError(err)
	}
	return map[string]string{
		"operationId":   payload.OperationID,
		"sandboxId":     job.GetResourceId(),
		"ownerRunnerId": payload.OwnerRunnerID,
		"volumeId":      payload.VolumeID,
		"subpath":       payload.Subpath,
		"outcome":       string(outcome),
	}, nil
}

func (e *Executor) confirmRecoveryJobInProgress(ctx context.Context, jobID string) error {
	if e.client == nil || e.client.JobsAPI == nil {
		return fmt.Errorf("API client is unavailable to verify recovery job liveness")
	}
	currentJob, _, err := e.client.JobsAPI.GetJob(ctx, jobID).Execute()
	if err != nil {
		return fmt.Errorf("verify recovery job %s liveness: %w", jobID, err)
	}
	if currentJob == nil || currentJob.GetStatus() != apiclient.JOBSTATUS_IN_PROGRESS {
		status := apiclient.JobStatus("")
		if currentJob != nil {
			status = currentJob.GetStatus()
		}
		return fmt.Errorf("recovery job %s is no longer IN_PROGRESS (status=%s)", jobID, status)
	}
	return nil
}

func (e *Executor) recoverSandboxWorkspace(ctx context.Context, job *apiclient.Job) (any, func(context.Context) error, error) {
	var payload RecoverSandboxWorkspacePayload
	if err := e.parsePayload(job.Payload, &payload); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal payload: %w", err)
	}
	if !canonicalV4UUID(payload.OperationID) || !canonicalV4UUID(payload.OwnerRunnerID) ||
		payload.Sandbox.Id != job.GetResourceId() {
		return nil, nil, fmt.Errorf("invalid workspace recovery identity")
	}

	// Fence stale/timed-out jobs before inspecting or mutating any container.
	if err := e.confirmRecoveryJobInProgress(ctx, job.GetId()); err != nil {
		return nil, nil, common.FormatRecoverableError(err)
	}

	containerID, daemonVersion, err := e.docker.RecoverLocalWorkspace(
		ctx,
		payload.Sandbox,
		payload.OriginalVolumeID,
		payload.OriginalVolumeSubpath,
		docker.RecoverLocalWorkspaceOptions{
			OperationID:  payload.OperationID,
			SandboxState: payload.SandboxState,
			ConfirmActive: func(confirmCtx context.Context) error {
				return e.confirmRecoveryJobInProgress(confirmCtx, job.GetId())
			},
		},
	)
	if err != nil {
		return nil, nil, common.FormatRecoverableError(err)
	}

	sandboxID := job.GetResourceId()
	operationID := payload.OperationID
	cleanupOnConflict := func(cleanupCtx context.Context) error {
		return e.docker.CleanupUncommittedRecoveryContainer(cleanupCtx, sandboxID, containerID, operationID)
	}

	return map[string]any{
		"operationId":   payload.OperationID,
		"sandboxId":     sandboxID,
		"ownerRunnerId": payload.OwnerRunnerID,
		"status":        "running",
		"daemonVersion": daemonVersion,
	}, cleanupOnConflict, nil
}

func canonicalV4UUID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed.String() == value && parsed.Version() == 4
}

func (e *Executor) updateNetworkSettings(ctx context.Context, job *apiclient.Job) (any, error) {
	var updateNetworkSettingsDto dto.UpdateNetworkSettingsDTO
	err := e.parsePayload(job.Payload, &updateNetworkSettingsDto)
	if err != nil {
		return nil, common.FormatRecoverableError(fmt.Errorf("failed to unmarshal payload: %w", err))
	}

	return nil, e.docker.UpdateNetworkSettings(ctx, job.ResourceId, updateNetworkSettingsDto)
}

func (e *Executor) recoverSandbox(ctx context.Context, job *apiclient.Job) (any, error) {
	var recoverSandboxDto dto.RecoverSandboxDTO
	err := e.parsePayload(job.Payload, &recoverSandboxDto)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	err = e.docker.RecoverSandbox(ctx, job.ResourceId, recoverSandboxDto)
	if err != nil {
		return nil, common.FormatRecoverableError(err)
	}

	return nil, nil
}

func (e *Executor) pauseSandbox(ctx context.Context, job *apiclient.Job) (any, error) {
	return nil, fmt.Errorf("pause is not supported for sandbox type")
}

func (e *Executor) resizeSandbox(ctx context.Context, job *apiclient.Job) (any, error) {
	var resizeSandboxDto dto.ResizeSandboxDTO
	err := e.parsePayload(job.Payload, &resizeSandboxDto)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal payload: %w", err)
	}

	err = e.docker.Resize(ctx, job.ResourceId, resizeSandboxDto)
	if err != nil {
		common.ContainerOperationCount.WithLabelValues("resize", string(common.PrometheusOperationStatusFailure)).Inc()
		return nil, common.FormatRecoverableError(err)
	}

	common.ContainerOperationCount.WithLabelValues("resize", string(common.PrometheusOperationStatusSuccess)).Inc()

	return nil, nil
}
