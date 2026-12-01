/*
 * Copyright 2025 Daytona Platforms Inc.
 * SPDX-License-Identifier: AGPL-3.0
 */

import { LockCode } from '../common/redis-lock.provider'
import { Sandbox } from '../entities/sandbox.entity'
import { JobStatus } from '../enums/job-status.enum'
import { JobType } from '../enums/job-type.enum'
import { ResourceType } from '../enums/resource-type.enum'
import { RunnerState } from '../enums/runner-state.enum'
import { SandboxClass } from '../enums/sandbox-class.enum'
import { SandboxDesiredState } from '../enums/sandbox-desired-state.enum'
import { SandboxState } from '../enums/sandbox-state.enum'
import { SandboxStorageBackend } from '../enums/sandbox-storage-backend.enum'
import { SandboxWorkspaceRecoveryService } from './sandbox-workspace-recovery.service'
import { EntityNotFoundError } from 'typeorm'
import { v5 as uuidv5 } from 'uuid'

const sandboxId = '11111111-1111-4111-8111-111111111111'
const organizationId = '22222222-2222-4222-8222-222222222222'
const ownerRunnerId = '33333333-3333-4333-8333-333333333333'
const originalVolumeId = '44444444-4444-4444-8444-444444444444'
const replacementVolumeId = '55555555-5555-4555-8555-555555555555'
const operationId = '66666666-6666-4666-8666-666666666666'
const subpath = `sandboxes/${sandboxId}/workspace`

function sandbox(): Sandbox {
  return {
    id: sandboxId,
    name: 'destroyed-recovery-target',
    organizationId,
    runnerId: null,
    storageBackend: SandboxStorageBackend.LOCAL,
    state: SandboxState.DESTROYED,
    desiredState: SandboxDesiredState.DESTROYED,
    pending: false,
    snapshot: 'sandbox-snapshot',
    buildInfo: {
      snapshotRef: 'registry.test/sandbox@sha256:abc',
      dockerfileContent: 'FROM sandbox',
    },
    sandboxClass: SandboxClass.CONTAINER,
    osUser: 'daytona',
    authToken: 'sandbox-token',
    env: { PRESERVED: 'true' },
    cpu: 4,
    gpu: 0,
    mem: 8,
    disk: 50,
    region: 'local',
    volumes: [{ volumeId: originalVolumeId, mountPath: '/workspace', subpath }],
  } as unknown as Sandbox
}

const input = {
  operationId,
  ownerRunnerId,
  workspace: { volumeId: replacementVolumeId, mountPath: '/workspace' as const, subpath },
}

function operationStore() {
  return {
    get: jest.fn().mockResolvedValue(null),
    getActive: jest.fn().mockResolvedValue(null),
    begin: jest.fn().mockResolvedValue(true),
    complete: jest.fn().mockResolvedValue(undefined),
    fail: jest.fn().mockResolvedValue(true),
  }
}

describe('SandboxWorkspaceRecoveryService', () => {
  it('recovers stable sandbox identity on the exact owner and replacement workspace', async () => {
    const completedJob = {
      id: uuidv5('recover-workspace', operationId),
      type: JobType.RECOVER_SANDBOX_WORKSPACE,
      runnerId: ownerRunnerId,
      resourceType: ResourceType.SANDBOX,
      resourceId: sandboxId,
      status: JobStatus.COMPLETED,
      resultMetadata: JSON.stringify({
        operationId,
        sandboxId,
        ownerRunnerId,
        status: 'running',
        daemonVersion: 'test-daemon',
      }),
    }
    const sandboxRepository = {
      findOneOrFail: jest.fn().mockResolvedValue(sandbox()),
      updateWhere: jest.fn().mockImplementation(async (_id, update) => ({ ...sandbox(), ...update.updateData })),
    }
    const jobService = {
      createJob: jest.fn().mockImplementation(async (...args) => ({
        ...completedJob,
        payload: JSON.stringify(args[5]),
      })),
      findOne: jest.fn().mockResolvedValue(completedJob),
    }
    const store = operationStore()
    const service = new SandboxWorkspaceRecoveryService(
      sandboxRepository as never,
      {
        findOne: jest.fn().mockResolvedValue({
          id: ownerRunnerId,
          apiVersion: '2',
          region: 'local',
          state: RunnerState.READY,
          unschedulable: false,
          draining: false,
          serviceHealth: [{ serviceName: 'local-volume', healthy: true }],
        }),
      } as never,
      { getEntrypointFromDockerfile: jest.fn().mockReturnValue(['/entrypoint']) } as never,
      {} as never,
      { findOne: jest.fn().mockResolvedValue({ sandboxMetadata: { PRESERVED_METADATA: 'true' } }) } as never,
      { get: jest.fn().mockReturnValue('http://otel.test') } as never,
      { registerRestoredLocalVolume: jest.fn().mockResolvedValue({ id: replacementVolumeId }) } as never,
      jobService as never,
      {
        lock: jest.fn().mockResolvedValue(true),
        refreshOwned: jest.fn().mockResolvedValue(true),
        unlockOwned: jest.fn().mockResolvedValue(true),
      } as never,
      store as never,
    )

    await expect(service.recover(sandboxId, organizationId, input)).resolves.toEqual({
      outcome: 'recovered',
      operationId,
      sandboxId,
      externalId: sandboxId,
      ownerRunnerId,
      status: 'running',
      workspace: input.workspace,
    })

    const jobPayload = jobService.createJob.mock.calls[0][5]
    expect(jobService.createJob.mock.calls[0].slice(0, 5)).toEqual([
      null,
      JobType.RECOVER_SANDBOX_WORKSPACE,
      ownerRunnerId,
      ResourceType.SANDBOX,
      sandboxId,
    ])
    expect(jobPayload).toMatchObject({
      operationId,
      ownerRunnerId,
      originalVolumeId,
      originalVolumeSubpath: subpath,
      sandboxState: SandboxState.DESTROYED,
      sandbox: {
        id: sandboxId,
        volumes: [
          { volumeId: replacementVolumeId, mountPath: '/workspace', subpath },
          { volumeId: replacementVolumeId, mountPath: '/config', subpath },
        ],
      },
    })
    expect(sandboxRepository.updateWhere).toHaveBeenCalledWith(
      sandboxId,
      expect.objectContaining({
        updateData: expect.objectContaining({
          state: SandboxState.STARTED,
          desiredState: SandboxDesiredState.STARTED,
          runnerId: ownerRunnerId,
          volumes: [
            { volumeId: replacementVolumeId, mountPath: '/workspace', subpath },
            { volumeId: replacementVolumeId, mountPath: '/config', subpath },
          ],
        }),
      }),
    )
    expect(store.complete).toHaveBeenCalledTimes(1)
  })

  it('rejects a replacement subpath belonging to another sandbox before mutation', async () => {
    const jobService = { createJob: jest.fn() }
    const service = new SandboxWorkspaceRecoveryService(
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      jobService as never,
      {} as never,
      operationStore() as never,
    )

    await expect(
      service.recover(sandboxId, organizationId, {
        ...input,
        workspace: {
          ...input.workspace,
          subpath: 'sandboxes/88888888-8888-4888-8888-888888888888/workspace',
        },
      }),
    ).rejects.toThrow('Invalid exact workspace recovery request')
    expect(jobService.createJob).not.toHaveBeenCalled()
  })

  it('replays a completed recovery after the sandbox is already running', async () => {
    const result = {
      outcome: 'recovered' as const,
      operationId,
      sandboxId,
      externalId: sandboxId,
      ownerRunnerId,
      status: 'running' as const,
      workspace: input.workspace,
    }
    const recovered = {
      ...sandbox(),
      state: SandboxState.STARTED,
      desiredState: SandboxDesiredState.STARTED,
      runnerId: ownerRunnerId,
      volumes: [
        { volumeId: replacementVolumeId, mountPath: '/workspace', subpath },
        { volumeId: replacementVolumeId, mountPath: '/config', subpath },
      ],
    } as Sandbox
    const store = operationStore()
    store.get.mockResolvedValue({ status: 'complete', sandboxId, ...input, result })
    const jobService = { createJob: jest.fn() }
    const service = new SandboxWorkspaceRecoveryService(
      { findOneOrFail: jest.fn().mockResolvedValue(recovered) } as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      jobService as never,
      {} as never,
      store as never,
    )

    await expect(service.recover(sandboxId, organizationId, input)).resolves.toEqual(result)
    expect(jobService.createJob).not.toHaveBeenCalled()
  })

  it('completes a running operation after activation survived an API interruption', async () => {
    const recovered = {
      ...sandbox(),
      state: SandboxState.STARTED,
      desiredState: SandboxDesiredState.STARTED,
      runnerId: ownerRunnerId,
      volumes: [
        { volumeId: replacementVolumeId, mountPath: '/workspace', subpath },
        { volumeId: replacementVolumeId, mountPath: '/config', subpath },
      ],
    } as Sandbox
    const store = operationStore()
    store.get.mockResolvedValue({ status: 'running', sandboxId, ...input })
    const volumeService = { registerRestoredLocalVolume: jest.fn().mockResolvedValue({ id: replacementVolumeId }) }
    const jobService = { createJob: jest.fn(), findOne: jest.fn() }
    const service = new SandboxWorkspaceRecoveryService(
      { findOneOrFail: jest.fn().mockResolvedValue(recovered) } as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      volumeService as never,
      jobService as never,
      {
        lock: jest.fn().mockResolvedValue(true),
        refreshOwned: jest.fn().mockResolvedValue(true),
        unlockOwned: jest.fn().mockResolvedValue(true),
      } as never,
      store as never,
    )

    await expect(service.recover(sandboxId, organizationId, input)).resolves.toMatchObject({
      outcome: 'recovered',
      sandboxId,
      ownerRunnerId,
    })
    expect(volumeService.registerRestoredLocalVolume).toHaveBeenCalledWith(replacementVolumeId, organizationId)
    expect(jobService.createJob).not.toHaveBeenCalled()
    expect(jobService.findOne).not.toHaveBeenCalled()
    expect(store.complete).toHaveBeenCalledTimes(1)
  })

  it('releases active lock and marks operation failed when Runner rejects the recovery job', async () => {
    const failedJob = {
      id: uuidv5('recover-workspace', operationId),
      type: JobType.RECOVER_SANDBOX_WORKSPACE,
      runnerId: ownerRunnerId,
      resourceType: ResourceType.SANDBOX,
      resourceId: sandboxId,
      status: JobStatus.FAILED,
      errorMessage: 'sandbox compute must be destroyed before workspace operation',
    }
    const jobService = {
      createJob: jest.fn().mockImplementation(async (...args) => ({
        ...failedJob,
        payload: JSON.stringify(args[5]),
      })),
      findOne: jest.fn().mockResolvedValue(failedJob),
    }
    const store = operationStore()
    const service = new SandboxWorkspaceRecoveryService(
      { findOneOrFail: jest.fn().mockResolvedValue(sandbox()), updateWhere: jest.fn() } as never,
      {
        findOne: jest.fn().mockResolvedValue({
          id: ownerRunnerId,
          apiVersion: '2',
          region: 'local',
          state: RunnerState.READY,
          unschedulable: false,
          draining: false,
          serviceHealth: [{ serviceName: 'local-volume', healthy: true }],
        }),
      } as never,
      { getEntrypointFromDockerfile: jest.fn().mockReturnValue(['/entrypoint']) } as never,
      {} as never,
      { findOne: jest.fn().mockResolvedValue({ sandboxMetadata: {} }) } as never,
      { get: jest.fn().mockReturnValue('http://otel.test') } as never,
      { registerRestoredLocalVolume: jest.fn() } as never,
      jobService as never,
      {
        lock: jest.fn().mockResolvedValue(true),
        refreshOwned: jest.fn().mockResolvedValue(true),
        unlockOwned: jest.fn().mockResolvedValue(true),
      } as never,
      store as never,
    )

    await expect(service.recover(sandboxId, organizationId, input)).rejects.toThrow(
      'Runner rejected exact workspace recovery',
    )
    expect(store.fail).toHaveBeenCalledWith(sandboxId, operationId, 'Runner rejected exact workspace recovery')
    expect(store.complete).not.toHaveBeenCalled()
  })

  it('releases active lock and fails operation on unexpected error after begin without leaking internal details', async () => {
    const jobService = {
      createJob: jest.fn().mockRejectedValue(new Error('db connection dropped: password=secret')),
      findOne: jest.fn(),
    }
    const store = operationStore()
    const service = new SandboxWorkspaceRecoveryService(
      { findOneOrFail: jest.fn().mockResolvedValue(sandbox()) } as never,
      {
        findOne: jest.fn().mockResolvedValue({
          id: ownerRunnerId,
          apiVersion: '2',
          region: 'local',
          state: RunnerState.READY,
          unschedulable: false,
          draining: false,
          serviceHealth: [{ serviceName: 'local-volume', healthy: true }],
        }),
      } as never,
      { getEntrypointFromDockerfile: jest.fn().mockReturnValue(['/entrypoint']) } as never,
      {} as never,
      { findOne: jest.fn().mockResolvedValue({ sandboxMetadata: {} }) } as never,
      { get: jest.fn().mockReturnValue('http://otel.test') } as never,
      { registerRestoredLocalVolume: jest.fn() } as never,
      jobService as never,
      {
        lock: jest.fn().mockResolvedValue(true),
        refreshOwned: jest.fn().mockResolvedValue(true),
        unlockOwned: jest.fn().mockResolvedValue(true),
      } as never,
      store as never,
    )

    await expect(service.recover(sandboxId, organizationId, input)).rejects.toThrow('db connection dropped')
    expect(store.fail).toHaveBeenCalledWith(sandboxId, operationId, 'Workspace recovery operation failed')
  })

  it('does not mark operation failed when DB activation already succeeded and only store.complete failed', async () => {
    const completedJob = {
      id: uuidv5('recover-workspace', operationId),
      type: JobType.RECOVER_SANDBOX_WORKSPACE,
      runnerId: ownerRunnerId,
      resourceType: ResourceType.SANDBOX,
      resourceId: sandboxId,
      status: JobStatus.COMPLETED,
      resultMetadata: JSON.stringify({
        operationId,
        sandboxId,
        ownerRunnerId,
        status: 'running',
        daemonVersion: 'test-daemon',
      }),
    }
    const store = operationStore()
    store.complete.mockRejectedValue(new Error('transient redis timeout'))
    const service = new SandboxWorkspaceRecoveryService(
      {
        findOneOrFail: jest.fn().mockResolvedValue(sandbox()),
        updateWhere: jest.fn().mockImplementation(async (_id, update) => ({ ...sandbox(), ...update.updateData })),
      } as never,
      {
        findOne: jest.fn().mockResolvedValue({
          id: ownerRunnerId,
          apiVersion: '2',
          region: 'local',
          state: RunnerState.READY,
          unschedulable: false,
          draining: false,
          serviceHealth: [{ serviceName: 'local-volume', healthy: true }],
        }),
      } as never,
      { getEntrypointFromDockerfile: jest.fn().mockReturnValue(['/entrypoint']) } as never,
      {} as never,
      { findOne: jest.fn().mockResolvedValue({ sandboxMetadata: {} }) } as never,
      { get: jest.fn().mockReturnValue('http://otel.test') } as never,
      { registerRestoredLocalVolume: jest.fn().mockResolvedValue({ id: replacementVolumeId }) } as never,
      {
        createJob: jest.fn().mockImplementation(async (...args) => ({
          ...completedJob,
          payload: JSON.stringify(args[5]),
        })),
        findOne: jest.fn().mockResolvedValue(completedJob),
      } as never,
      {
        lock: jest.fn().mockResolvedValue(true),
        refreshOwned: jest.fn().mockResolvedValue(true),
        unlockOwned: jest.fn().mockResolvedValue(true),
      } as never,
      store as never,
    )

    await expect(service.recover(sandboxId, organizationId, input)).rejects.toThrow('transient redis timeout')
    expect(store.fail).not.toHaveBeenCalled()
  })

  it('heals a stale running replay when its underlying DB job is already terminal FAILED', async () => {
    const failedJob = {
      id: uuidv5('recover-workspace', operationId),
      type: JobType.RECOVER_SANDBOX_WORKSPACE,
      runnerId: ownerRunnerId,
      resourceType: ResourceType.SANDBOX,
      resourceId: sandboxId,
      status: JobStatus.FAILED,
    }
    const store = operationStore()
    store.get.mockResolvedValue({ status: 'running', sandboxId, ...input })
    const lockProvider = {
      lock: jest.fn(),
      unlockOwned: jest.fn().mockResolvedValue(true),
    }
    const service = new SandboxWorkspaceRecoveryService(
      { findOneOrFail: jest.fn().mockResolvedValue(sandbox()) } as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      { createJob: jest.fn(), findOne: jest.fn().mockResolvedValue(failedJob) } as never,
      lockProvider as never,
      store as never,
    )

    await expect(service.recover(sandboxId, organizationId, input)).rejects.toThrow(
      'Runner rejected exact workspace recovery',
    )
    expect(store.fail).toHaveBeenCalledWith(sandboxId, operationId, 'Runner rejected exact workspace recovery')
    expect(lockProvider.unlockOwned).toHaveBeenCalledTimes(1)
    expect(lockProvider.lock).not.toHaveBeenCalled()
  })

  it('preserves request fingerprint check and returns terminal conflict when replaying a failed operation', async () => {
    const store = operationStore()
    store.get.mockResolvedValue({
      status: 'failed',
      sandboxId,
      ...input,
      errorMessage: 'Runner rejected exact workspace recovery',
    })
    const jobService = { createJob: jest.fn(), findOne: jest.fn() }
    const service = new SandboxWorkspaceRecoveryService(
      { findOneOrFail: jest.fn().mockResolvedValue(sandbox()) } as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      jobService as never,
      {} as never,
      store as never,
    )

    // Mismatched fingerprint still returns 400 BadRequestException
    await expect(
      service.recover(sandboxId, organizationId, {
        ...input,
        workspace: {
          ...input.workspace,
          volumeId: '77777777-7777-4777-8777-777777777777',
        },
      }),
    ).rejects.toThrow('Workspace recovery operation does not match its original request')

    // Matching replay returns terminal failure without creating a new job
    await expect(service.recover(sandboxId, organizationId, input)).rejects.toThrow(
      'Runner rejected exact workspace recovery',
    )
    expect(jobService.createJob).not.toHaveBeenCalled()
  })

  it('heals a stale active lock left by a failed prior operation so a fresh operationId succeeds immediately', async () => {
    const staleOperationId = '99999999-9999-4999-8999-999999999999'
    const staleJobId = uuidv5('recover-workspace', staleOperationId)
    const freshJobId = uuidv5('recover-workspace', operationId)
    const staleFailedJob = {
      id: staleJobId,
      type: JobType.RECOVER_SANDBOX_WORKSPACE,
      runnerId: ownerRunnerId,
      resourceType: ResourceType.SANDBOX,
      resourceId: sandboxId,
      status: JobStatus.FAILED,
    }
    const freshCompletedJob = {
      id: freshJobId,
      type: JobType.RECOVER_SANDBOX_WORKSPACE,
      runnerId: ownerRunnerId,
      resourceType: ResourceType.SANDBOX,
      resourceId: sandboxId,
      status: JobStatus.COMPLETED,
      resultMetadata: JSON.stringify({
        operationId,
        sandboxId,
        ownerRunnerId,
        status: 'running',
        daemonVersion: 'test-daemon',
      }),
    }
    const store = operationStore()
    store.begin.mockResolvedValueOnce(false).mockResolvedValueOnce(true)
    store.getActive.mockResolvedValue(staleOperationId)
    const jobService = {
      createJob: jest.fn().mockImplementation(async (...args) => ({
        ...freshCompletedJob,
        payload: JSON.stringify(args[5]),
      })),
      findOne: jest.fn().mockImplementation(async (id: string) => {
        if (id === staleJobId) return staleFailedJob
        if (id === freshJobId) return freshCompletedJob
        return null
      }),
    }
    const service = new SandboxWorkspaceRecoveryService(
      {
        findOneOrFail: jest.fn().mockResolvedValue(sandbox()),
        updateWhere: jest.fn().mockImplementation(async (_id, update) => ({ ...sandbox(), ...update.updateData })),
      } as never,
      {
        findOne: jest.fn().mockResolvedValue({
          id: ownerRunnerId,
          apiVersion: '2',
          region: 'local',
          state: RunnerState.READY,
          unschedulable: false,
          draining: false,
          serviceHealth: [{ serviceName: 'local-volume', healthy: true }],
        }),
      } as never,
      { getEntrypointFromDockerfile: jest.fn().mockReturnValue(['/entrypoint']) } as never,
      {} as never,
      { findOne: jest.fn().mockResolvedValue({ sandboxMetadata: {} }) } as never,
      { get: jest.fn().mockReturnValue('http://otel.test') } as never,
      { registerRestoredLocalVolume: jest.fn().mockResolvedValue({ id: replacementVolumeId }) } as never,
      jobService as never,
      {
        lock: jest.fn().mockResolvedValue(true),
        refreshOwned: jest.fn().mockResolvedValue(true),
        unlockOwned: jest.fn().mockResolvedValue(true),
      } as never,
      store as never,
    )

    await expect(service.recover(sandboxId, organizationId, input)).resolves.toMatchObject({
      outcome: 'recovered',
      operationId,
      sandboxId,
    })
    expect(store.fail).toHaveBeenCalledWith(sandboxId, staleOperationId, 'Runner rejected exact workspace recovery')
    expect(store.begin).toHaveBeenCalledTimes(2)
    expect(store.complete).toHaveBeenCalledTimes(1)
  })

  it('refuses to steal an active lock when the prior operation job is still IN_PROGRESS', async () => {
    const activeOperationId = '99999999-9999-4999-8999-999999999999'
    const activeJobId = uuidv5('recover-workspace', activeOperationId)
    const store = operationStore()
    store.begin.mockResolvedValue(false)
    store.getActive.mockResolvedValue(activeOperationId)
    const jobService = {
      createJob: jest.fn(),
      findOne: jest.fn().mockResolvedValue({
        id: activeJobId,
        type: JobType.RECOVER_SANDBOX_WORKSPACE,
        runnerId: ownerRunnerId,
        resourceType: ResourceType.SANDBOX,
        resourceId: sandboxId,
        status: JobStatus.IN_PROGRESS,
      }),
    }
    const service = new SandboxWorkspaceRecoveryService(
      { findOneOrFail: jest.fn().mockResolvedValue(sandbox()) } as never,
      {
        findOne: jest.fn().mockResolvedValue({
          id: ownerRunnerId,
          apiVersion: '2',
          region: 'local',
          state: RunnerState.READY,
          unschedulable: false,
          draining: false,
          serviceHealth: [{ serviceName: 'local-volume', healthy: true }],
        }),
      } as never,
      { getEntrypointFromDockerfile: jest.fn().mockReturnValue(['/entrypoint']) } as never,
      {} as never,
      { findOne: jest.fn().mockResolvedValue({ sandboxMetadata: {} }) } as never,
      { get: jest.fn().mockReturnValue('http://otel.test') } as never,
      { registerRestoredLocalVolume: jest.fn() } as never,
      jobService as never,
      {
        lock: jest.fn().mockResolvedValue(true),
        refreshOwned: jest.fn().mockResolvedValue(true),
        unlockOwned: jest.fn().mockResolvedValue(true),
      } as never,
      store as never,
    )

    await expect(service.recover(sandboxId, organizationId, input)).rejects.toThrow(
      'Workspace recovery operation is already in progress',
    )
    expect(store.fail).not.toHaveBeenCalled()
    expect(jobService.createJob).not.toHaveBeenCalled()
  })

  it('heals a dead state-change lock held by a failed prior recovery operation', async () => {
    const deadOperationId = '99999999-9999-4999-8999-999999999999'
    const deadJobId = uuidv5('recover-workspace', deadOperationId)
    const freshJobId = uuidv5('recover-workspace', operationId)
    const freshCompletedJob = {
      id: freshJobId,
      type: JobType.RECOVER_SANDBOX_WORKSPACE,
      runnerId: ownerRunnerId,
      resourceType: ResourceType.SANDBOX,
      resourceId: sandboxId,
      status: JobStatus.COMPLETED,
      resultMetadata: JSON.stringify({
        operationId,
        sandboxId,
        ownerRunnerId,
        status: 'running',
        daemonVersion: 'test-daemon',
      }),
    }
    const store = operationStore()
    const lockProvider = {
      lock: jest.fn().mockResolvedValueOnce(false).mockResolvedValueOnce(true),
      getCode: jest.fn().mockResolvedValue(new LockCode(deadOperationId)),
      refreshOwned: jest.fn().mockResolvedValue(true),
      unlockOwned: jest.fn().mockResolvedValue(true),
    }
    const jobService = {
      createJob: jest.fn().mockImplementation(async (...args) => ({
        ...freshCompletedJob,
        payload: JSON.stringify(args[5]),
      })),
      findOne: jest.fn().mockImplementation(async (id: string) => {
        if (id === deadJobId) {
          return {
            id: deadJobId,
            type: JobType.RECOVER_SANDBOX_WORKSPACE,
            runnerId: ownerRunnerId,
            resourceType: ResourceType.SANDBOX,
            resourceId: sandboxId,
            status: JobStatus.FAILED,
          }
        }
        return freshCompletedJob
      }),
    }
    const service = new SandboxWorkspaceRecoveryService(
      {
        findOneOrFail: jest.fn().mockResolvedValue(sandbox()),
        updateWhere: jest.fn().mockImplementation(async (_id, update) => ({ ...sandbox(), ...update.updateData })),
      } as never,
      {
        findOne: jest.fn().mockResolvedValue({
          id: ownerRunnerId,
          apiVersion: '2',
          region: 'local',
          state: RunnerState.READY,
          unschedulable: false,
          draining: false,
          serviceHealth: [{ serviceName: 'local-volume', healthy: true }],
        }),
      } as never,
      { getEntrypointFromDockerfile: jest.fn().mockReturnValue(['/entrypoint']) } as never,
      {} as never,
      { findOne: jest.fn().mockResolvedValue({ sandboxMetadata: {} }) } as never,
      { get: jest.fn().mockReturnValue('http://otel.test') } as never,
      { registerRestoredLocalVolume: jest.fn().mockResolvedValue({ id: replacementVolumeId }) } as never,
      jobService as never,
      lockProvider as never,
      store as never,
    )

    await expect(service.recover(sandboxId, organizationId, input)).resolves.toMatchObject({
      outcome: 'recovered',
      operationId,
      sandboxId,
    })
    expect(store.fail).toHaveBeenCalledWith(sandboxId, deadOperationId, 'Runner rejected exact workspace recovery')
    expect(lockProvider.unlockOwned).toHaveBeenCalledWith(expect.any(String), expect.any(LockCode))
    expect(lockProvider.lock).toHaveBeenCalledTimes(2)
  })
})

it('reads retained metadata first and materializes it only under the original state-change lock', async () => {
  const trace: string[] = []
  let held = false
  const repository = {
    findOneOrFail: jest.fn().mockRejectedValue(new EntityNotFoundError(Sandbox, { id: sandboxId })),
    retainedWorkspaceRecoverySandbox: jest.fn(async (id, org, runner, materialize) => {
      expect([id, org, runner]).toEqual([sandboxId, organizationId, ownerRunnerId])
      expect(held).toBe(materialize)
      trace.push(materialize ? 'materialize' : 'peek')
      return sandbox()
    }),
    updateWhere: jest.fn(async (_id, update) => ({ ...sandbox(), ...update.updateData })),
  }
  const jobs = {
    createJob: jest.fn(async (...args) => {
      trace.push('create-compute')
      return {
        id: uuidv5('recover-workspace', operationId), type: JobType.RECOVER_SANDBOX_WORKSPACE,
        runnerId: ownerRunnerId, resourceType: ResourceType.SANDBOX, resourceId: sandboxId,
        status: JobStatus.COMPLETED, payload: JSON.stringify(args[5]),
        resultMetadata: JSON.stringify({ operationId, sandboxId, ownerRunnerId, status: 'running', daemonVersion: 'test-daemon' }),
      }
    }),
  }
  const service = new SandboxWorkspaceRecoveryService(
    repository as never,
    { findOne: async () => ({ id: ownerRunnerId, apiVersion: '2', region: 'local', state: RunnerState.READY,
      unschedulable: false, draining: false, serviceHealth: [{ serviceName: 'local-volume', healthy: true }] }) } as never,
    { getEntrypointFromDockerfile: () => ['/entrypoint'] } as never,
    {} as never, { findOne: async () => ({}) } as never, { get: () => undefined } as never,
    { registerRestoredLocalVolume: async () => undefined } as never, jobs as never,
    { lock: async () => { held = true; trace.push('lock'); return true },
      refreshOwned: async () => held, unlockOwned: async () => { held = false; return true } } as never,
    operationStore() as never,
  )
  await expect(service.recover(sandboxId, organizationId, input)).resolves.toMatchObject({
    outcome: 'recovered', sandboxId, ownerRunnerId,
  })
  expect(trace).toEqual(['peek', 'lock', 'materialize', 'create-compute'])
  expect(held).toBe(false)
})
