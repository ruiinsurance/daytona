// Copyright 2025 Daytona Platforms Inc.
// SPDX-License-Identifier: AGPL-3.0

package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/daytonaio/runner/pkg/api/dto"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
)

type localWorkspaceRemovalOutcome string

const (
	localWorkspaceRemoved       localWorkspaceRemovalOutcome = "removed"
	localWorkspaceAlreadyAbsent localWorkspaceRemovalOutcome = "already_absent"

	// recoveryOperationIDLabel stamps containers created by RECOVER_SANDBOX_WORKSPACE.
	// Set only internally inside package docker (never read from user/org metadata)
	// so uncommitted or orphaned recovery containers can be identified safely.
	recoveryOperationIDLabel = "daytona.recovery_operation_id"

	uncommittedRecoveryCleanupTimeout = 30 * time.Second
)

// RecoverLocalWorkspaceOptions carries control-plane provenance and liveness
// fencing used to distinguish uncommitted/orphaned recovery containers from
// live or original sandbox compute.
type RecoverLocalWorkspaceOptions struct {
	OperationID   string
	SandboxState  string
	ConfirmActive func(context.Context) error
}

// DestroyLocalWorkspace removes one canonical local-workspace slice after
// proving that the sandbox compute and every overlapping Docker mount are gone.
func (d *DockerClient) DestroyLocalWorkspace(
	ctx context.Context,
	sandboxID string,
	volumeID string,
	subpath string,
) (localWorkspaceRemovalOutcome, error) {
	if err := d.assertSandboxComputeAbsent(ctx, sandboxID); err != nil {
		return "", err
	}
	activeMountSources, err := d.activeContainerMountSources(ctx)
	if err != nil {
		return "", err
	}

	return removeLocalWorkspace(d.localVolumeRoot, sandboxID, volumeID, subpath, activeMountSources)
}

// RecoverLocalWorkspace creates compute only after proving the exact restored
// workspace already exists and cannot overlap an existing container mount.
//
// Unlike DestroyLocalWorkspace (which must ALWAYS fail closed when any container
// exists), RecoverLocalWorkspace can safely clean up an untracked orphan container
// left behind by a prior failed or timed-out recovery attempt ONLY when:
//   - all input, original-workspace, and replacement-workspace invariants pass
//     first (excluding only the proven orphan container itself);
//   - control-plane state is not "stopped" (requires "destroyed", or legacy
//     empty state combined with our internal daytona.recovery_operation_id label
//     and exact replacement-volume bind mount);
//   - the existing container does NOT mount the original workspace and only
//     mounts canonical non-original workspace slice(s) for this exact sandbox;
//   - opts.ConfirmActive verifies this job is still IN_PROGRESS right before
//     container removal; and
//   - removal targets ONLY the container's immutable Docker ID with
//     RemoveVolumes: false, never deleting any host /workspace directory.
func (d *DockerClient) RecoverLocalWorkspace(
	ctx context.Context,
	sandbox dto.CreateSandboxDTO,
	originalVolumeID string,
	originalSubpath string,
	opts RecoverLocalWorkspaceOptions,
) (string, string, error) {
	if !isCanonicalV4UUID(sandbox.Id) {
		return "", "", fmt.Errorf("invalid sandbox identity")
	}
	if opts.OperationID != "" && !isCanonicalV4UUID(opts.OperationID) {
		return "", "", fmt.Errorf("invalid workspace recovery operation identity")
	}
	if err := validateLocalVolumePair(sandbox.Volumes); err != nil {
		return "", "", err
	}
	var workspace *dto.VolumeDTO
	for index := range sandbox.Volumes {
		if sandbox.Volumes[index].MountPath == "/workspace" {
			workspace = &sandbox.Volumes[index]
			break
		}
	}
	if workspace == nil || workspace.Subpath == nil {
		return "", "", fmt.Errorf("recovery requires an exact local workspace")
	}
	if !isValidVolumeId(originalVolumeID) {
		return "", "", fmt.Errorf("invalid original local workspace identity")
	}
	if originalVolumeID == workspace.VolumeId {
		return "", "", fmt.Errorf("recovery replacement must differ from original local workspace")
	}
	rootPath, err := validateLocalVolumeRoot(d.localVolumeRoot)
	if err != nil {
		return "", "", err
	}

	var orphanContainer *container.InspectResponse
	if inspected, inspectErr := d.apiClient.ContainerInspect(ctx, sandbox.Id); inspectErr == nil {
		if !isSafeOrphanRecoveryContainer(&inspected, rootPath, sandbox.Id, originalVolumeID, workspace.VolumeId, opts.SandboxState) {
			return "", "", fmt.Errorf("sandbox compute must be destroyed before workspace operation")
		}
		orphanContainer = &inspected
	} else if !errdefs.IsNotFound(inspectErr) {
		return "", "", fmt.Errorf("inspect sandbox compute before workspace operation: %w", inspectErr)
	}

	excludeContainerID := ""
	if orphanContainer != nil {
		excludeContainerID = orphanContainer.ID
	}
	activeMountSources, err := d.activeContainerMountSourcesExcluding(ctx, excludeContainerID)
	if err != nil {
		return "", "", err
	}
	originalMissingOrEmpty, err := probeLocalWorkspaceMissingOrEmpty(
		d.localVolumeRoot,
		sandbox.Id,
		originalVolumeID,
		originalSubpath,
		activeMountSources,
	)
	if err != nil {
		return "", "", err
	}
	if !originalMissingOrEmpty {
		return "", "", fmt.Errorf("original local workspace is still available")
	}
	if err := validateLocalWorkspaceForRecovery(
		d.localVolumeRoot,
		sandbox.Id,
		workspace.VolumeId,
		*workspace.Subpath,
		activeMountSources,
	); err != nil {
		return "", "", err
	}

	if orphanContainer != nil {
		if opts.ConfirmActive != nil {
			if err := opts.ConfirmActive(ctx); err != nil {
				return "", "", err
			}
		}
		if d.logger != nil {
			d.logger.WarnContext(ctx, "Removing orphaned uncommitted recovery container before workspace recovery",
				"sandboxId", sandbox.Id, "orphanContainerId", orphanContainer.ID, "operationId", opts.OperationID)
		}
		if err := d.removeRecoveryContainerByID(ctx, orphanContainer.ID); err != nil {
			return "", "", fmt.Errorf("remove orphaned recovery container %s: %w", orphanContainer.ID, err)
		}
		if err := d.assertSandboxComputeAbsent(ctx, sandbox.Id); err != nil {
			return "", "", err
		}
	}

	var extraLabels map[string]string
	if opts.OperationID != "" {
		extraLabels = map[string]string{recoveryOperationIDLabel: opts.OperationID}
	}
	containerID, daemonVersion, err := d.create(ctx, sandbox, extraLabels)
	if err != nil {
		// If ContainerCreate succeeded before Start or network attach failed, remove
		// only the container stamped with this operationID without touching /workspace.
		if opts.OperationID != "" {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), uncommittedRecoveryCleanupTimeout)
			defer cancel()
			if cleanupErr := d.CleanupUncommittedRecoveryContainer(cleanupCtx, sandbox.Id, "", opts.OperationID); cleanupErr != nil && d.logger != nil {
				d.logger.WarnContext(ctx, "Failed to clean up half-created recovery container",
					"sandboxId", sandbox.Id, "operationId", opts.OperationID, "error", cleanupErr)
			}
		}
		return "", "", err
	}
	return containerID, daemonVersion, nil
}

// CleanupUncommittedRecoveryContainer removes a container created by a
// RECOVER_SANDBOX_WORKSPACE attempt that was never committed by the control
// plane (e.g. Create failed during Start, or UpdateJobStatus returned 409
// Conflict because the job had already timed out).
//
// Safety invariants:
//   - Verifies the currently inspected container carries the exact internal
//     daytona.recovery_operation_id label matching operationID (and exact Docker
//     containerID when provided) before removing, so it can never remove a newer
//     committed container.
//   - Removes ONLY the container by its immutable Docker ID with
//     RemoveVolumes: false; never deletes any host /workspace bind-mount
//     directory on disk.
func (d *DockerClient) CleanupUncommittedRecoveryContainer(
	ctx context.Context,
	sandboxID string,
	containerID string,
	operationID string,
) error {
	if !isCanonicalV4UUID(sandboxID) || !isCanonicalV4UUID(operationID) {
		return fmt.Errorf("invalid recovery container cleanup identity")
	}
	inspected, err := d.apiClient.ContainerInspect(ctx, sandboxID)
	if err != nil {
		if errdefs.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("inspect uncommitted recovery container: %w", err)
	}
	if inspected.ContainerJSONBase == nil || inspected.ID == "" {
		return nil
	}
	if containerID != "" && inspected.ID != containerID {
		return nil
	}
	if inspected.Config == nil || inspected.Config.Labels[recoveryOperationIDLabel] != operationID {
		return nil
	}
	return d.removeRecoveryContainerByID(ctx, inspected.ID)
}

func (d *DockerClient) removeRecoveryContainerByID(ctx context.Context, containerID string) error {
	if containerID == "" {
		return fmt.Errorf("missing recovery container ID")
	}
	err := d.apiClient.ContainerRemove(ctx, containerID, container.RemoveOptions{
		Force:         true,
		RemoveVolumes: false,
	})
	if err != nil && !errdefs.IsNotFound(err) {
		return err
	}
	if d.netRulesManager != nil && len(containerID) >= 12 {
		shortID := containerID[:12]
		go func() {
			if netErr := d.netRulesManager.DeleteNetworkRules(shortID); netErr != nil && d.logger != nil {
				d.logger.ErrorContext(context.Background(), "Failed to delete uncommitted recovery container network settings", "error", netErr)
			}
		}()
	}
	return nil
}

func isSafeOrphanRecoveryContainer(
	inspected *container.InspectResponse,
	rootPath string,
	sandboxID string,
	originalVolumeID string,
	replacementVolumeID string,
	sandboxState string,
) bool {
	if inspected == nil || inspected.ContainerJSONBase == nil || inspected.ID == "" {
		return false
	}
	// Never auto-remove compute if control plane reports a non-destroyed state
	// (e.g. "stopped"). Empty sandboxState is only allowed for legacy APIs when
	// the container itself proves recovery provenance on replacementVolumeID.
	if sandboxState != "" && sandboxState != "destroyed" {
		return false
	}

	hasRecoveryLabel := inspected.Config != nil &&
		isCanonicalV4UUID(inspected.Config.Labels[recoveryOperationIDLabel])

	originalTargetPath := filepath.Join(rootPath, volumeMountPrefix+originalVolumeID, "sandboxes", sandboxID, "workspace")
	replacementTargetPath := filepath.Join(rootPath, volumeMountPrefix+replacementVolumeID, "sandboxes", sandboxID, "workspace")

	workspaceMountedOnNonOriginal := false
	workspaceMatchesReplacement := false

	for _, mountPoint := range inspected.Mounts {
		if mountPoint.Source == "" {
			continue
		}
		cleanSource := filepath.Clean(mountPoint.Source)
		if pathsOverlap(originalTargetPath, cleanSource) {
			return false
		}
		if !pathsOverlap(rootPath, cleanSource) {
			continue
		}
		if mountPoint.Type != mount.TypeBind {
			return false
		}
		volID, ok := localWorkspaceVolumeID(rootPath, sandboxID, cleanSource)
		if !ok || volID == originalVolumeID {
			return false
		}
		if mountPoint.Destination == "/workspace" {
			workspaceMountedOnNonOriginal = true
			if cleanSource == replacementTargetPath {
				workspaceMatchesReplacement = true
			}
		}
	}

	if !workspaceMountedOnNonOriginal {
		return false
	}
	if sandboxState == "destroyed" {
		return true
	}
	// Legacy API without sandboxState: require BOTH the internal recovery label
	// AND an exact match on the requested replacement volume.
	return hasRecoveryLabel && workspaceMatchesReplacement
}

func localWorkspaceVolumeID(rootPath, sandboxID, sourcePath string) (string, bool) {
	if !filepath.IsAbs(sourcePath) {
		return "", false
	}
	rel, err := filepath.Rel(rootPath, filepath.Clean(sourcePath))
	if err != nil {
		return "", false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 4 ||
		!strings.HasPrefix(parts[0], volumeMountPrefix) ||
		parts[1] != "sandboxes" ||
		parts[2] != sandboxID ||
		parts[3] != "workspace" {
		return "", false
	}
	volumeID := strings.TrimPrefix(parts[0], volumeMountPrefix)
	if !isValidVolumeId(volumeID) {
		return "", false
	}
	return volumeID, true
}

func probeLocalWorkspaceMissingOrEmpty(
	localVolumeRoot string,
	sandboxID string,
	volumeID string,
	subpath string,
	activeMountSources []string,
) (bool, error) {
	if !isCanonicalV4UUID(sandboxID) || !isValidVolumeId(volumeID) {
		return false, fmt.Errorf("invalid original local workspace identity")
	}
	if subpath != "sandboxes/"+sandboxID+"/workspace" {
		return false, fmt.Errorf("original local workspace subpath does not belong to sandbox")
	}
	rootPath, err := validateLocalVolumeRoot(localVolumeRoot)
	if err != nil {
		return false, err
	}
	relativeTarget := filepath.Join(volumeMountPrefix+volumeID, "sandboxes", sandboxID, "workspace")
	targetPath := filepath.Join(rootPath, relativeTarget)
	if filepath.Clean(targetPath) != targetPath || !pathWithin(rootPath, targetPath) || targetPath == rootPath {
		return false, fmt.Errorf("original local workspace target is not canonical")
	}
	for _, source := range activeMountSources {
		if pathsOverlap(targetPath, source) {
			return false, fmt.Errorf("original local workspace is referenced by an active container mount")
		}
	}

	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return false, fmt.Errorf("open local volume root: %w", err)
	}
	defer root.Close()
	components := strings.Split(filepath.ToSlash(relativeTarget), "/")
	var originalInfo os.FileInfo
	for index := range components {
		componentPath := filepath.Join(components[:index+1]...)
		info, inspectErr := root.Lstat(componentPath)
		if errors.Is(inspectErr, os.ErrNotExist) {
			return true, nil
		}
		if inspectErr != nil {
			return false, fmt.Errorf("inspect original workspace component: %w", inspectErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return false, fmt.Errorf("original workspace path contains a symbolic link")
		}
		if !info.IsDir() {
			return false, fmt.Errorf("original workspace component is not a directory")
		}
		originalInfo = info
	}
	// An empty placeholder is not a usable workspace. Only inspect it;
	// recovery creates compute against the separately verified replacement.
	original, err := root.Open(relativeTarget)
	if err != nil {
		return false, fmt.Errorf("open original workspace: %w", err)
	}
	defer original.Close()
	openedInfo, err := original.Stat()
	if err != nil || !os.SameFile(originalInfo, openedInfo) {
		return false, fmt.Errorf("original workspace identity changed during recovery")
	}
	_, err = original.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect original workspace entries: %w", err)
	}
	return false, nil
}

func (d *DockerClient) assertSandboxComputeAbsent(ctx context.Context, sandboxID string) error {
	if !isCanonicalV4UUID(sandboxID) {
		return fmt.Errorf("invalid sandbox identity")
	}
	if _, err := d.apiClient.ContainerInspect(ctx, sandboxID); err == nil {
		return fmt.Errorf("sandbox compute must be destroyed before workspace operation")
	} else if !errdefs.IsNotFound(err) {
		return fmt.Errorf("inspect sandbox compute before workspace operation: %w", err)
	}
	return nil
}

func (d *DockerClient) activeContainerMountSources(ctx context.Context) ([]string, error) {
	return d.activeContainerMountSourcesExcluding(ctx, "")
}

func (d *DockerClient) activeContainerMountSourcesExcluding(ctx context.Context, excludeContainerID string) ([]string, error) {
	containers, err := d.apiClient.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("list container mounts before workspace operation: %w", err)
	}
	activeMountSources := make([]string, 0)
	for _, inspected := range containers {
		if excludeContainerID != "" && inspected.ID == excludeContainerID {
			continue
		}
		for _, mountPoint := range inspected.Mounts {
			if mountPoint.Source != "" {
				activeMountSources = append(activeMountSources, mountPoint.Source)
			}
		}
	}
	return activeMountSources, nil
}

func removeLocalWorkspace(
	localVolumeRoot string,
	sandboxID string,
	volumeID string,
	subpath string,
	activeMountSources []string,
) (localWorkspaceRemovalOutcome, error) {
	if !isCanonicalV4UUID(sandboxID) || !isValidVolumeId(volumeID) {
		return "", fmt.Errorf("invalid local workspace identity")
	}
	expectedSubpath := "sandboxes/" + sandboxID + "/workspace"
	if subpath != expectedSubpath {
		return "", fmt.Errorf("local workspace subpath does not belong to sandbox")
	}

	rootPath, err := validateLocalVolumeRoot(localVolumeRoot)
	if err != nil {
		return "", err
	}
	relativeTarget := filepath.Join(volumeMountPrefix+volumeID, "sandboxes", sandboxID, "workspace")
	targetPath := filepath.Join(rootPath, relativeTarget)
	if filepath.Clean(targetPath) != targetPath || !pathWithin(rootPath, targetPath) || targetPath == rootPath {
		return "", fmt.Errorf("local workspace target is not canonical")
	}
	for _, source := range activeMountSources {
		if pathsOverlap(targetPath, source) {
			return "", fmt.Errorf("local workspace is referenced by an active container mount")
		}
	}

	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return "", fmt.Errorf("open local volume root: %w", err)
	}
	defer root.Close()

	components := strings.Split(filepath.ToSlash(relativeTarget), "/")
	for index := range components {
		componentPath := filepath.Join(components[:index+1]...)
		info, inspectErr := root.Lstat(componentPath)
		if errors.Is(inspectErr, os.ErrNotExist) {
			return localWorkspaceAlreadyAbsent, nil
		}
		if inspectErr != nil {
			return "", fmt.Errorf("inspect local workspace component: %w", inspectErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("local workspace path contains a symbolic link")
		}
		if !info.IsDir() {
			return "", fmt.Errorf("local workspace component is not a directory")
		}
	}

	if err := root.RemoveAll(relativeTarget); err != nil {
		return "", fmt.Errorf("remove exact local workspace: %w", err)
	}
	if _, err := root.Lstat(relativeTarget); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			return "", fmt.Errorf("local workspace still exists after removal")
		}
		return "", fmt.Errorf("verify local workspace removal: %w", err)
	}
	return localWorkspaceRemoved, nil
}

func validateLocalWorkspaceForRecovery(
	localVolumeRoot string,
	sandboxID string,
	volumeID string,
	subpath string,
	activeMountSources []string,
) error {
	if !isCanonicalV4UUID(sandboxID) || !isValidVolumeId(volumeID) {
		return fmt.Errorf("invalid local workspace identity")
	}
	if subpath != "sandboxes/"+sandboxID+"/workspace" {
		return fmt.Errorf("local workspace subpath does not belong to sandbox")
	}
	rootPath, err := validateLocalVolumeRoot(localVolumeRoot)
	if err != nil {
		return err
	}
	relativeTarget := filepath.Join(volumeMountPrefix+volumeID, "sandboxes", sandboxID, "workspace")
	targetPath := filepath.Join(rootPath, relativeTarget)
	if filepath.Clean(targetPath) != targetPath || !pathWithin(rootPath, targetPath) || targetPath == rootPath {
		return fmt.Errorf("local workspace target is not canonical")
	}
	for _, source := range activeMountSources {
		if pathsOverlap(targetPath, source) {
			return fmt.Errorf("local workspace is referenced by an active container mount")
		}
	}

	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return fmt.Errorf("open local volume root: %w", err)
	}
	defer root.Close()
	components := strings.Split(filepath.ToSlash(relativeTarget), "/")
	for index := range components {
		componentPath := filepath.Join(components[:index+1]...)
		info, inspectErr := root.Lstat(componentPath)
		if inspectErr != nil {
			return fmt.Errorf("inspect restored workspace component: %w", inspectErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("restored workspace path contains a symbolic link")
		}
		if !info.IsDir() {
			return fmt.Errorf("restored workspace component is not a directory")
		}
	}
	workspace, err := root.Open(relativeTarget)
	if err != nil {
		return fmt.Errorf("open restored workspace: %w", err)
	}
	defer workspace.Close()
	entries, err := workspace.Readdirnames(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("inspect restored workspace contents: %w", err)
	}
	if len(entries) == 0 {
		return fmt.Errorf("restored workspace must not be empty")
	}
	return nil
}

func pathsOverlap(first string, second string) bool {
	if !filepath.IsAbs(second) {
		return false
	}
	cleanSecond := filepath.Clean(second)
	return pathWithin(first, cleanSecond) || pathWithin(cleanSecond, first)
}

func pathWithin(parent string, candidate string) bool {
	relativePath, err := filepath.Rel(parent, candidate)
	return err == nil && relativePath != ".." && !strings.HasPrefix(relativePath, ".."+string(filepath.Separator))
}
