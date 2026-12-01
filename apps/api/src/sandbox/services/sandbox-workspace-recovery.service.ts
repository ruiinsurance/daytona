/*
 * Copyright 2025 Daytona Platforms Inc.
 * SPDX-License-Identifier: AGPL-3.0
 */

import { BadRequestException, ConflictException, Injectable, ServiceUnavailableException } from '@nestjs/common'
import type { CreateSandboxDTO, RegistryDTO } from '@daytona/runner-api-client'
import { v5 as uuidv5 } from 'uuid'
import { EntityNotFoundError } from 'typeorm'
import { TypedConfigService } from '../../config/typed-config.service'
import { DockerRegistry } from '../../docker-registry/entities/docker-registry.entity'
import { DockerRegistryService } from '../../docker-registry/services/docker-registry.service'
import { OrganizationService } from '../../organization/services/organization.service'
import { isCanonicalV4Uuid } from '../../common/utils/uuid'
import { LockCode, RedisLockProvider } from '../common/redis-lock.provider'
import { Job } from '../entities/job.entity'
import { Runner } from '../entities/runner.entity'
import { Sandbox } from '../entities/sandbox.entity'
import { Snapshot } from '../entities/snapshot.entity'
import type { SandboxVolume } from '../dto/sandbox.dto'
import { JobStatus } from '../enums/job-status.enum'
import { JobType } from '../enums/job-type.enum'
import { ResourceType } from '../enums/resource-type.enum'
import { RunnerState } from '../enums/runner-state.enum'
import { SandboxDesiredState } from '../enums/sandbox-desired-state.enum'
import { SandboxState } from '../enums/sandbox-state.enum'
import { SandboxStorageBackend } from '../enums/sandbox-storage-backend.enum'
import {
  buildRunnerVolumes,
  reportsLocalVolumeCapability,
  type LocalVolumeMount,
} from '../local-volume/local-volume.contract'
import { SandboxRepository } from '../repositories/sandbox.repository'
import { isRegistryBasedSandboxClass } from '../utils/sandbox-class.util'
import { getStateChangeLockKey } from '../utils/lock-key.util'
import { JobService } from './job.service'
import { RunnerService } from './runner.service'
import {
  SandboxWorkspaceRecoveryOperationRecord,
  SandboxWorkspaceRecoveryOperationStore,
} from './sandbox-workspace-recovery-operation.store'
import { SnapshotService } from './snapshot.service'
import { VolumeService } from './volume.service'

const RECOVERY_LOCK_TTL_SECONDS = 15 * 60
const RECOVERY_LOCK_HEARTBEAT_MS = 60 * 1000
const JOB_POLL_INTERVAL_MS = 250
const JOB_POLL_ATTEMPTS = 15 * 60 * (1000 / JOB_POLL_INTERVAL_MS)

export interface RecoverSandboxWorkspaceInput {
  expectedSnapshot?: string
  operationId: string
  ownerRunnerId: string
  workspace: { volumeId: string; mountPath: '/workspace'; subpath: string }
}

export interface SandboxWorkspaceRecoveryResult {
  outcome: 'recovered'
  operationId: string
  sandboxId: string
  externalId: string
  ownerRunnerId: string
  status: 'running'
  workspace: RecoverSandboxWorkspaceInput['workspace']
}

export interface SandboxWorkspaceRecoveryPendingResult {
  outcome: 'operation_in_progress'
  operationId: string
  sandboxId: string
}

export type SandboxWorkspaceRecoveryResponse = SandboxWorkspaceRecoveryResult | SandboxWorkspaceRecoveryPendingResult

interface ResolvedRecoverySnapshot {
  ref: string
  entrypoint?: string[]
  registry?: DockerRegistry
}

@Injectable()
export class SandboxWorkspaceRecoveryService {
  constructor(
    private readonly sandboxRepository: SandboxRepository,
    private readonly runnerService: RunnerService,
    private readonly snapshotService: SnapshotService,
    private readonly dockerRegistryService: DockerRegistryService,
    private readonly organizationService: OrganizationService,
    private readonly configService: TypedConfigService,
    private readonly volumeService: VolumeService,
    private readonly jobService: JobService,
    private readonly redisLockProvider: RedisLockProvider,
    private readonly operationStore: SandboxWorkspaceRecoveryOperationStore,
  ) {}

  async recover(
    sandboxId: string,
    organizationId: string,
    input: RecoverSandboxWorkspaceInput,
  ): Promise<SandboxWorkspaceRecoveryResponse> {
    this.validateRequest(sandboxId, input)
    let sandbox = await this.loadSandbox(sandboxId, organizationId, input.ownerRunnerId, input.expectedSnapshot)
    const replay = await this.operationStore.get(sandboxId, input.operationId)
    if (replay) {
      const replayed = this.replayOperation(replay, input, sandbox)
      if (replayed.outcome !== 'operation_in_progress') return replayed
      // Heal stale 'running' records whose underlying DB job has already reached
      // terminal FAILED (e.g. Runner rejection/timeout after an API interruption),
      // while avoiding unnecessary DB job reads when activation already succeeded.
      if (!this.isExactRecoveredSandbox(sandbox, input)) {
        const existingJob = await this.findRecoveryJobForOperation(sandboxId, input.operationId)
        if (existingJob?.status === JobStatus.FAILED) {
          if (typeof this.operationStore.fail === 'function') {
            await this.operationStore
              .fail(sandboxId, input.operationId, 'Runner rejected exact workspace recovery')
              .catch(() => undefined)
          }
          if (typeof this.redisLockProvider.unlockOwned === 'function') {
            await this.redisLockProvider
              .unlockOwned(getStateChangeLockKey(sandboxId), new LockCode(input.operationId))
              .catch(() => undefined)
          }
          throw new ConflictException('Runner rejected exact workspace recovery')
        }
      }
    }
    if (!replay) {
      this.validateRecoverableState(sandbox)
      this.validateOriginalIdentity(sandbox, input.ownerRunnerId)
    }

    const lockKey = getStateChangeLockKey(sandboxId)
    const lockCode = new LockCode(input.operationId)
    if (!(await this.redisLockProvider.lock(lockKey, RECOVERY_LOCK_TTL_SECONDS, lockCode))) {
      if (replay) return this.replayOperation(replay, input, sandbox)
      const healedLock = await this.tryHealFailedStateChangeLock(sandboxId, lockKey, input.operationId)
      if (!healedLock || !(await this.redisLockProvider.lock(lockKey, RECOVERY_LOCK_TTL_SECONDS, lockCode))) {
        throw new ConflictException('Sandbox state change is already in progress')
      }
    }
    let lockLost = false
    let operationRecorded = false
    let activated = false
    const heartbeat = setInterval(() => {
      this.redisLockProvider
        .refreshOwned(lockKey, RECOVERY_LOCK_TTL_SECONDS, lockCode)
        .then((refreshed) => {
          if (!refreshed) lockLost = true
        })
        .catch(() => {
          lockLost = true
        })
    }, RECOVERY_LOCK_HEARTBEAT_MS)
    heartbeat.unref()
    const assertLockOwned = async () => {
      if (lockLost || !(await this.redisLockProvider.refreshOwned(lockKey, RECOVERY_LOCK_TTL_SECONDS, lockCode))) {
        throw new ConflictException('Workspace recovery lock ownership was lost')
      }
    }

    try {
      sandbox = await this.loadSandbox(sandboxId, organizationId, input.ownerRunnerId, input.expectedSnapshot, true)
      if (replay?.status === 'running' && this.isExactRecoveredSandbox(sandbox, input)) {
        await assertLockOwned()
        await this.volumeService.registerRestoredLocalVolume(input.workspace.volumeId, sandbox.organizationId)
        const result = this.recoveredResult(sandbox.id, input)
        await this.operationStore.complete(sandbox.id, input, result)
        return result
      }
      this.validateRecoverableState(sandbox)
      const originalWorkspace = this.validateOriginalIdentity(sandbox, input.ownerRunnerId)
      if (originalWorkspace.volumeId === input.workspace.volumeId) {
        throw new ConflictException('Recovery replacement must differ from the original physical Volume')
      }
      const owner = await this.loadOwner(input.ownerRunnerId)
      if (owner.region !== sandbox.region) {
        throw new ConflictException('Exact owner Runner region does not match the recovery sandbox')
      }
      const snapshot = await this.resolveSnapshot(sandbox, owner)
      if (input.expectedSnapshot) {
        const expected = await this.snapshotService.getSnapshotByName(input.expectedSnapshot, organizationId)
        if (expected.ref !== snapshot.ref) throw new ConflictException('Persisted recovery snapshot does not match provider metadata')
      }
      const organization = await this.organizationService.findOne(sandbox.organizationId)
      let resuming = replay?.status === 'running'
      if (!resuming && !(await this.operationStore.begin(sandboxId, input))) {
        const existing = await this.operationStore.get(sandboxId, input.operationId)
        if (!existing) {
          const healedActive = await this.tryHealFailedActiveOperation(sandboxId, input.operationId)
          if (!healedActive || !(await this.operationStore.begin(sandboxId, input))) {
            throw new ConflictException('Workspace recovery operation is already in progress')
          }
        } else {
          const replayed = this.replayOperation(existing, input, sandbox)
          if (replayed.outcome !== 'operation_in_progress') return replayed
          resuming = true
        }
      }
      operationRecorded = true

      const createPayload = this.buildCreatePayload(sandbox, snapshot, input, organization?.sandboxMetadata)
      const jobPayload = {
        operationId: input.operationId,
        ownerRunnerId: owner.id,
        originalVolumeId: originalWorkspace.volumeId,
        originalVolumeSubpath: originalWorkspace.subpath,
        sandboxState: sandbox.state,
        sandbox: createPayload,
      }
      await assertLockOwned()
      const jobId = uuidv5('recover-workspace', input.operationId)
      const existingJob = resuming ? await this.jobService.findOne(jobId) : null
      const job =
        existingJob ??
        (await this.jobService.createJob(
          null,
          JobType.RECOVER_SANDBOX_WORKSPACE,
          owner.id,
          ResourceType.SANDBOX,
          sandbox.id,
          jobPayload,
          jobId,
        ))
      this.validateRecoveryJob(job, jobId, sandbox.id, input, originalWorkspace, createPayload)
      const completed = await this.waitForJob(job, input)
      const daemonVersion = this.validateJobEvidence(completed, sandbox.id, input)
      const replacementVolumes = this.replacementSandboxVolumes(input)
      await assertLockOwned()
      await this.volumeService.registerRestoredLocalVolume(input.workspace.volumeId, sandbox.organizationId)
      const updated = await this.sandboxRepository.updateWhere(sandbox.id, {
        updateData: {
          state: SandboxState.STARTED,
          desiredState: SandboxDesiredState.STARTED,
          pending: false,
          runnerId: owner.id,
          volumes: replacementVolumes,
          errorReason: null,
          recoverable: false,
          daemonVersion,
        },
        whereCondition: {
          state: sandbox.state,
          desiredState: sandbox.desiredState,
          pending: false,
          runnerId: sandbox.runnerId,
        },
      })
      if (!this.isExactRecoveredSandbox(updated, input)) {
        throw new ConflictException('Recovered sandbox identity changed during activation')
      }
      activated = true
      const result = this.recoveredResult(sandbox.id, input)
      await this.operationStore.complete(sandbox.id, input, result)
      return result
    } catch (error) {
      if (operationRecorded && !activated) {
        const shouldPreserveCompletedJob =
          error instanceof ConflictException &&
          error.message === 'Workspace recovery lock ownership was lost' &&
          (await this.findRecoveryJobForOperation(sandboxId, input.operationId).catch(() => null))?.status ===
            JobStatus.COMPLETED
        if (!shouldPreserveCompletedJob && typeof this.operationStore.fail === 'function') {
          await this.operationStore
            .fail(sandboxId, input.operationId, this.failureMessageForStore(error))
            .catch(() => undefined)
        }
      }
      throw error
    } finally {
      clearInterval(heartbeat)
      await this.redisLockProvider.unlockOwned(lockKey, lockCode)
    }
  }

  private validateRequest(sandboxId: string, input: RecoverSandboxWorkspaceInput): void {
    if (
      !isCanonicalV4Uuid(sandboxId) ||
      !isCanonicalV4Uuid(input.operationId) ||
      !isCanonicalV4Uuid(input.ownerRunnerId) ||
      !isCanonicalV4Uuid(input.workspace?.volumeId) ||
      input.workspace?.mountPath !== '/workspace' ||
      input.workspace?.subpath !== `sandboxes/${sandboxId}/workspace`
    ) {
      throw new BadRequestException('Invalid exact workspace recovery request')
    }
    if (input.expectedSnapshot !== undefined && (typeof input.expectedSnapshot !== 'string' ||
      input.expectedSnapshot.trim().length === 0 || input.expectedSnapshot.length > 256)) {
      throw new BadRequestException('Invalid persisted recovery snapshot')
    }
  }

  private async loadSandbox(
    sandboxId: string, organizationId: string, ownerRunnerId: string, expectedSnapshot?: string, materialize = false,
  ): Promise<Sandbox> {
    try {
      return await this.sandboxRepository.findOneOrFail({ where: { id: sandboxId, organizationId }, relations: ['buildInfo'] })
    } catch (error) {
      if (!(error instanceof EntityNotFoundError)) throw error
      // Only the dedicated recovery protocol can reconstruct this row. The
      // first lookup is read-only; materialization happens under its Redis lock.
      try {
        return await this.sandboxRepository.retainedWorkspaceRecoverySandbox(sandboxId, organizationId, ownerRunnerId, materialize)
      } catch (retainedError) {
        if (!(retainedError instanceof EntityNotFoundError)) throw retainedError
        return this.sandboxRepository.historicalWorkspaceRecoverySandbox(sandboxId, organizationId, ownerRunnerId, expectedSnapshot, materialize)
      }
    }
  }

  private validateRecoverableState(sandbox: Sandbox): void {
    if (
      sandbox.pending ||
      (sandbox.state === SandboxState.STOPPED && sandbox.desiredState !== SandboxDesiredState.STOPPED) ||
      (sandbox.state === SandboxState.DESTROYED && sandbox.desiredState !== SandboxDesiredState.DESTROYED) ||
      (sandbox.state !== SandboxState.STOPPED && sandbox.state !== SandboxState.DESTROYED)
    ) {
      throw new ConflictException('Sandbox is not in a recoverable compute state')
    }
  }

  private validateOriginalIdentity(sandbox: Sandbox, ownerRunnerId: string): LocalVolumeMount & { subpath: string } {
    try {
      if ((sandbox.runnerId ?? sandbox.prevRunnerId) != null && (sandbox.runnerId ?? sandbox.prevRunnerId) !== ownerRunnerId) {
        throw new Error('owner mismatch')
      }
      const workspace = buildRunnerVolumes(sandbox).find((volume) => volume.mountPath === '/workspace')
      if (!workspace?.subpath) throw new Error('missing original workspace')
      return workspace as LocalVolumeMount & { subpath: string }
    } catch {
      throw new ConflictException('Original local workspace identity is invalid')
    }
  }

  private async loadOwner(ownerRunnerId: string): Promise<Runner> {
    const owner = await this.runnerService.findOne(ownerRunnerId)
    if (
      !owner ||
      owner.id !== ownerRunnerId ||
      owner.apiVersion !== '2' ||
      owner.state !== RunnerState.READY ||
      owner.unschedulable ||
      owner.draining ||
      !reportsLocalVolumeCapability(owner.serviceHealth)
    ) {
      throw new ServiceUnavailableException('Exact owner Runner is unavailable for workspace recovery')
    }
    return owner
  }

  private async resolveSnapshot(sandbox: Sandbox, owner: Runner): Promise<ResolvedRecoverySnapshot> {
    if (sandbox.buildInfo?.snapshotRef) {
      return {
        ref: sandbox.buildInfo.snapshotRef,
        entrypoint: this.snapshotService.getEntrypointFromDockerfile(sandbox.buildInfo.dockerfileContent),
      }
    }
    const snapshot: Snapshot = await this.snapshotService.getSnapshotByName(sandbox.snapshot, sandbox.organizationId)
    const registry = isRegistryBasedSandboxClass(snapshot.sandboxClass)
      ? ((await this.dockerRegistryService.findInternalRegistryBySnapshotRef(snapshot.ref, owner.region)) ?? undefined)
      : undefined
    return { ref: snapshot.ref, entrypoint: snapshot.entrypoint, registry }
  }

  private buildCreatePayload(
    sandbox: Sandbox,
    snapshot: ResolvedRecoverySnapshot,
    input: RecoverSandboxWorkspaceInput,
    sandboxMetadata?: Record<string, string>,
  ): CreateSandboxDTO {
    const registry: RegistryDTO | undefined = snapshot.registry
      ? {
          project: snapshot.registry.project,
          url: snapshot.registry.url.replace(/^(https?:\/\/)/, ''),
          username: snapshot.registry.username,
          password: snapshot.registry.password,
        }
      : undefined
    const volumes = [
      { ...input.workspace, backend: SandboxStorageBackend.LOCAL },
      { ...input.workspace, mountPath: '/config', backend: SandboxStorageBackend.LOCAL },
    ]
    return {
      id: sandbox.id,
      name: sandbox.name,
      userId: sandbox.organizationId,
      snapshot: snapshot.ref,
      osUser: sandbox.osUser,
      cpuQuota: sandbox.cpu,
      gpuQuota: sandbox.gpu,
      memoryQuota: sandbox.mem,
      storageQuota: sandbox.disk,
      env: sandbox.env,
      registry,
      entrypoint: snapshot.entrypoint,
      volumes,
      networkBlockAll: sandbox.networkBlockAll,
      networkAllowList: sandbox.networkAllowList,
      domainAllowList: sandbox.domainAllowList,
      metadata: { ...sandboxMetadata, sandboxName: sandbox.name },
      authToken: sandbox.authToken,
      otelEndpoint: this.configService.get('otelCollector.endpointUrl'),
      organizationId: sandbox.organizationId,
      regionId: sandbox.region,
      linkedSandboxId: sandbox.linkedSandboxId ?? undefined,
      sandboxClass: sandbox.sandboxClass,
    }
  }

  private replacementSandboxVolumes(input: RecoverSandboxWorkspaceInput): SandboxVolume[] {
    return [{ ...input.workspace }, { ...input.workspace, mountPath: '/config' }]
  }

  private replayOperation(
    record: SandboxWorkspaceRecoveryOperationRecord,
    input: RecoverSandboxWorkspaceInput,
    sandbox: Sandbox,
  ): SandboxWorkspaceRecoveryResponse {
    if (
      record.ownerRunnerId !== input.ownerRunnerId ||
      (record.expectedSnapshot !== input.expectedSnapshot &&
        (record.expectedSnapshot !== undefined || input.expectedSnapshot !== sandbox.snapshot)) ||
      record.workspace.volumeId !== input.workspace.volumeId ||
      record.workspace.mountPath !== input.workspace.mountPath ||
      record.workspace.subpath !== input.workspace.subpath
    ) {
      throw new BadRequestException('Workspace recovery operation does not match its original request')
    }
    if (record.status === 'complete') {
      let workspace
      try {
        workspace = buildRunnerVolumes(sandbox).find((volume) => volume.mountPath === '/workspace')
      } catch {
        throw new ConflictException('Recovered sandbox workspace identity is invalid')
      }
      if (
        sandbox.state !== SandboxState.STARTED ||
        sandbox.desiredState !== SandboxDesiredState.STARTED ||
        sandbox.pending ||
        sandbox.runnerId !== input.ownerRunnerId ||
        workspace?.volumeId !== input.workspace.volumeId ||
        workspace?.subpath !== input.workspace.subpath
      ) {
        throw new ConflictException('Recovered sandbox identity changed after operation completion')
      }
      return record.result
    }
    if (record.status === 'failed') {
      throw new ConflictException(record.errorMessage || 'Workspace recovery operation failed')
    }
    return { outcome: 'operation_in_progress', operationId: record.operationId, sandboxId: record.sandboxId }
  }

  private async findRecoveryJobForOperation(sandboxId: string, operationId: string): Promise<Job | null> {
    if (typeof this.jobService.findOne !== 'function') return null
    const jobId = uuidv5('recover-workspace', operationId)
    const job = await this.jobService.findOne(jobId)
    if (
      !job ||
      job.id !== jobId ||
      job.type !== JobType.RECOVER_SANDBOX_WORKSPACE ||
      job.resourceType !== ResourceType.SANDBOX ||
      job.resourceId !== sandboxId
    ) {
      return null
    }
    return job
  }

  private async tryHealFailedActiveOperation(sandboxId: string, currentOperationId: string): Promise<boolean> {
    if (typeof this.operationStore.getActive !== 'function' || typeof this.operationStore.fail !== 'function') {
      return false
    }
    const activeOperationId = await this.operationStore.getActive(sandboxId)
    if (!activeOperationId || activeOperationId === currentOperationId || !isCanonicalV4Uuid(activeOperationId)) {
      return false
    }
    const activeJob = await this.findRecoveryJobForOperation(sandboxId, activeOperationId)
    if (activeJob?.status !== JobStatus.FAILED) {
      return false
    }
    await this.operationStore.fail(sandboxId, activeOperationId, 'Runner rejected exact workspace recovery')
    return true
  }

  private async tryHealFailedStateChangeLock(
    sandboxId: string,
    lockKey: string,
    currentOperationId: string,
  ): Promise<boolean> {
    if (
      typeof this.redisLockProvider.getCode !== 'function' ||
      typeof this.redisLockProvider.unlockOwned !== 'function'
    ) {
      return false
    }
    const holder = await this.redisLockProvider.getCode(lockKey)
    if (!holder) {
      return false
    }
    const holderOperationId = holder.getCode()
    if (!holderOperationId || holderOperationId === currentOperationId || !isCanonicalV4Uuid(holderOperationId)) {
      return false
    }
    const holderJob = await this.findRecoveryJobForOperation(sandboxId, holderOperationId)
    if (holderJob?.status !== JobStatus.FAILED) {
      return false
    }
    if (typeof this.operationStore.fail === 'function') {
      await this.operationStore
        .fail(sandboxId, holderOperationId, 'Runner rejected exact workspace recovery')
        .catch(() => undefined)
    }
    await this.redisLockProvider.unlockOwned(lockKey, holder)
    return true
  }

  private failureMessageForStore(error: unknown): string {
    if (
      error instanceof ConflictException ||
      error instanceof ServiceUnavailableException ||
      error instanceof BadRequestException
    ) {
      return error.message
    }
    return 'Workspace recovery operation failed'
  }

  private isExactRecoveredSandbox(sandbox: Sandbox, input: RecoverSandboxWorkspaceInput): boolean {
    let workspace
    try {
      workspace = buildRunnerVolumes(sandbox).find((volume) => volume.mountPath === '/workspace')
    } catch {
      return false
    }
    return (
      sandbox.state === SandboxState.STARTED &&
      sandbox.desiredState === SandboxDesiredState.STARTED &&
      !sandbox.pending &&
      sandbox.runnerId === input.ownerRunnerId &&
      workspace?.volumeId === input.workspace.volumeId &&
      workspace?.subpath === input.workspace.subpath
    )
  }

  private recoveredResult(sandboxId: string, input: RecoverSandboxWorkspaceInput): SandboxWorkspaceRecoveryResult {
    return {
      outcome: 'recovered',
      operationId: input.operationId,
      sandboxId,
      externalId: sandboxId,
      ownerRunnerId: input.ownerRunnerId,
      status: 'running',
      workspace: input.workspace,
    }
  }

  private validateRecoveryJob(
    job: Job,
    jobId: string,
    sandboxId: string,
    input: RecoverSandboxWorkspaceInput,
    originalWorkspace: LocalVolumeMount & { subpath: string },
    createPayload: CreateSandboxDTO,
  ): void {
    const payload = job.getPayload
      ? job.getPayload<{
          operationId: string
          ownerRunnerId: string
          originalVolumeId: string
          originalVolumeSubpath: string
          sandbox: CreateSandboxDTO
        }>()
      : JSON.parse(job.payload ?? 'null')
    const payloadWorkspace = payload?.sandbox?.volumes?.find((volume) => volume.mountPath === '/workspace')
    if (
      job.id !== jobId ||
      job.type !== JobType.RECOVER_SANDBOX_WORKSPACE ||
      job.runnerId !== input.ownerRunnerId ||
      job.resourceType !== ResourceType.SANDBOX ||
      job.resourceId !== sandboxId ||
      payload?.operationId !== input.operationId ||
      payload?.ownerRunnerId !== input.ownerRunnerId ||
      payload?.originalVolumeId !== originalWorkspace.volumeId ||
      payload?.originalVolumeSubpath !== originalWorkspace.subpath ||
      payload?.sandbox?.id !== sandboxId ||
      payload?.sandbox?.snapshot !== createPayload.snapshot ||
      payloadWorkspace?.volumeId !== input.workspace.volumeId ||
      payloadWorkspace?.subpath !== input.workspace.subpath
    ) {
      throw new ConflictException('Runner job conflicts with workspace recovery operation')
    }
  }

  private async waitForJob(initial: Job, input: RecoverSandboxWorkspaceInput): Promise<Job> {
    for (let attempt = 0; attempt < JOB_POLL_ATTEMPTS; attempt += 1) {
      const job = attempt === 0 ? initial : await this.jobService.findOne(initial.id)
      if (
        !job ||
        job.id !== initial.id ||
        job.type !== JobType.RECOVER_SANDBOX_WORKSPACE ||
        job.runnerId !== input.ownerRunnerId ||
        job.resourceType !== ResourceType.SANDBOX ||
        job.resourceId !== initial.resourceId
      ) {
        throw new ConflictException('Runner job identity changed during workspace recovery')
      }
      if (job.status === JobStatus.COMPLETED) return job
      if (job.status === JobStatus.FAILED) throw new ConflictException('Runner rejected exact workspace recovery')
      await new Promise((resolve) => setTimeout(resolve, JOB_POLL_INTERVAL_MS))
    }
    throw new ServiceUnavailableException('Timed out waiting for exact workspace recovery')
  }

  private validateJobEvidence(job: Job, sandboxId: string, input: RecoverSandboxWorkspaceInput): string {
    const evidence = job.getResultMetadata ? job.getResultMetadata() : JSON.parse(job.resultMetadata ?? 'null')
    if (
      !evidence ||
      evidence.operationId !== input.operationId ||
      evidence.sandboxId !== sandboxId ||
      evidence.ownerRunnerId !== input.ownerRunnerId ||
      evidence.status !== 'running' ||
      typeof evidence.daemonVersion !== 'string' ||
      evidence.daemonVersion.length === 0 ||
      evidence.daemonVersion.length > 128
    ) {
      throw new ConflictException('Runner returned conflicting workspace recovery evidence')
    }
    return evidence.daemonVersion
  }
}
