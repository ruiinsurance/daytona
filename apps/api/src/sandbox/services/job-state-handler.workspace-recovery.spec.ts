/*
 * Copyright 2025 Daytona Platforms Inc.
 * SPDX-License-Identifier: AGPL-3.0
 */

import { Job } from '../entities/job.entity'
import { JobStatus } from '../enums/job-status.enum'
import { JobType } from '../enums/job-type.enum'
import { ResourceType } from '../enums/resource-type.enum'
import { JobStateHandlerService } from './job-state-handler.service'

const sandboxId = '11111111-1111-4111-8111-111111111111'
const ownerRunnerId = '33333333-3333-4333-8333-333333333333'
const operationId = '66666666-6666-4666-8666-666666666666'

describe('JobStateHandlerService workspace recovery reconciliation', () => {
  it('releases the recovery active lock and fails the operation record when RECOVER_SANDBOX_WORKSPACE fails', async () => {
    const repository = { findOne: jest.fn(), update: jest.fn(), updateWhere: jest.fn() }
    const events = { emit: jest.fn() }
    const workspaceRecoveryStore = { fail: jest.fn().mockResolvedValue(true) }
    const handler = new JobStateHandlerService(
      repository as never,
      {} as never,
      {} as never,
      {} as never,
      events as never,
      {} as never,
      workspaceRecoveryStore as never,
    )

    await handler.handleJobCompletion(
      new Job({
        type: JobType.RECOVER_SANDBOX_WORKSPACE,
        status: JobStatus.FAILED,
        runnerId: ownerRunnerId,
        resourceType: ResourceType.SANDBOX,
        resourceId: sandboxId,
        payload: JSON.stringify({ operationId, ownerRunnerId }),
        errorMessage: 'Job timed out - no update received for 10 minutes',
      }),
    )

    expect(workspaceRecoveryStore.fail).toHaveBeenCalledWith(
      sandboxId,
      operationId,
      'Runner rejected exact workspace recovery',
    )
    expect(repository.findOne).not.toHaveBeenCalled()
    expect(repository.update).not.toHaveBeenCalled()
    expect(repository.updateWhere).not.toHaveBeenCalled()
    expect(events.emit).not.toHaveBeenCalled()
  })

  it('does not touch the recovery operation store when RECOVER_SANDBOX_WORKSPACE completes', async () => {
    const workspaceRecoveryStore = { fail: jest.fn() }
    const handler = new JobStateHandlerService(
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      workspaceRecoveryStore as never,
    )

    await handler.handleJobCompletion(
      new Job({
        type: JobType.RECOVER_SANDBOX_WORKSPACE,
        status: JobStatus.COMPLETED,
        runnerId: ownerRunnerId,
        resourceType: ResourceType.SANDBOX,
        resourceId: sandboxId,
        payload: JSON.stringify({ operationId, ownerRunnerId }),
      }),
    )

    expect(workspaceRecoveryStore.fail).not.toHaveBeenCalled()
  })

  it('ignores failed RECOVER_SANDBOX_WORKSPACE jobs without an operationId payload', async () => {
    const workspaceRecoveryStore = { fail: jest.fn() }
    const handler = new JobStateHandlerService(
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      {} as never,
      workspaceRecoveryStore as never,
    )

    await handler.handleJobCompletion(
      new Job({
        type: JobType.RECOVER_SANDBOX_WORKSPACE,
        status: JobStatus.FAILED,
        runnerId: ownerRunnerId,
        resourceType: ResourceType.SANDBOX,
        resourceId: sandboxId,
        payload: JSON.stringify({ ownerRunnerId }),
      }),
    )

    expect(workspaceRecoveryStore.fail).not.toHaveBeenCalled()
  })
})
