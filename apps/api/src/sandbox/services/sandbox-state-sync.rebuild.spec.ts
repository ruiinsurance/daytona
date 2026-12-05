/*
 * Copyright 2025 Daytona Platforms Inc.
 * SPDX-License-Identifier: AGPL-3.0
 */

import axios from 'axios'
import { Sandbox } from '../entities/sandbox.entity'
import { SandboxState } from '../enums/sandbox-state.enum'
import { SandboxDesiredState } from '../enums/sandbox-desired-state.enum'
import { SandboxStorageBackend } from '../enums/sandbox-storage-backend.enum'
import { SandboxService } from './sandbox.service'

const id = '2ac7df13-5343-40ab-bd6c-227e3ae526fe'
const runnerId = '048c691e-1bcd-4cff-895c-95401303ff21'

function setup(storageBackend = SandboxStorageBackend.LOCAL) {
  const sandbox = Object.assign(new Sandbox(), {
    id,
    runnerId,
    storageBackend,
    name: 'sandbox',
    snapshot: 'snapshot-after-rebuild',
    state: SandboxState.STARTED,
    desiredState: SandboxDesiredState.STARTED,
    pending: false,
  })
  const sandboxRepository = { findOne: jest.fn().mockResolvedValue(sandbox), updateWhere: jest.fn() }
  const redisLockProvider = {
    lock: jest.fn().mockResolvedValue(true),
    refreshOwned: jest.fn().mockResolvedValue(true),
    unlockOwned: jest.fn().mockResolvedValue(true),
  }
  const rebuildOperations = { hasActive: jest.fn().mockResolvedValue(false) }
  const runnerService = {
    findOne: jest.fn().mockResolvedValue({ id: runnerId, apiUrl: 'http://runner:3003', apiKey: 'test-key' }),
  }
  const service: SandboxService = Object.assign(Object.create(SandboxService.prototype), {
    sandboxRepository,
    redisLockProvider,
    rebuildOperations,
    runnerService,
    logger: { debug: jest.fn(), warn: jest.fn() },
  })
  return { service, sandbox, sandboxRepository, redisLockProvider, rebuildOperations, runnerService }
}

afterEach(() => jest.restoreAllMocks())

it('ignores the transient destroyed observation when the rebuild owns the state lock', async () => {
  const { service, sandboxRepository, redisLockProvider, runnerService } = setup()
  redisLockProvider.lock.mockResolvedValue(false)

  await service.updateState(id, SandboxState.DESTROYED)

  expect(redisLockProvider.lock).toHaveBeenCalledWith(
    `sandbox:${id}:state-change`,
    expect.any(Number),
    expect.anything(),
  )
  expect(sandboxRepository.updateWhere).not.toHaveBeenCalled()
  expect(runnerService.findOne).not.toHaveBeenCalled()
  expect(redisLockProvider.unlockOwned).not.toHaveBeenCalled()
})

it('preserves an interrupted rebuild even after the state lock expires', async () => {
  const { service, sandboxRepository, rebuildOperations, runnerService, redisLockProvider } = setup()
  rebuildOperations.hasActive.mockResolvedValue(true)

  await service.updateState(id, SandboxState.DESTROYED)

  expect(rebuildOperations.hasActive).toHaveBeenCalledWith(id)
  expect(runnerService.findOne).not.toHaveBeenCalled()
  expect(sandboxRepository.updateWhere).not.toHaveBeenCalled()
  expect(redisLockProvider.unlockOwned).toHaveBeenCalledTimes(1)
})

it('ignores a delayed destroyed report after the replacement has started', async () => {
  const { service, sandboxRepository, redisLockProvider } = setup()
  const get = jest.spyOn(axios, 'get').mockResolvedValue({ data: { state: SandboxState.STARTED } })

  await service.updateState(id, SandboxState.DESTROYED)

  expect(get).toHaveBeenCalledWith(`http://runner:3003/sandboxes/${id}`, {
    headers: { Authorization: 'Bearer test-key' },
    timeout: expect.any(Number),
    maxRedirects: 0,
  })
  expect(sandboxRepository.updateWhere).not.toHaveBeenCalled()
  expect(redisLockProvider.unlockOwned).toHaveBeenCalledTimes(1)
})

it('still synchronizes a genuinely missing local container under the state lock', async () => {
  const { service, sandbox, sandboxRepository, redisLockProvider } = setup()
  jest.spyOn(axios, 'get').mockResolvedValue({ data: { state: SandboxState.DESTROYED } })

  await service.updateState(id, SandboxState.DESTROYED)

  const [key, , code] = redisLockProvider.lock.mock.calls[0]
  expect(redisLockProvider.refreshOwned).toHaveBeenCalledWith(key, expect.any(Number), code)
  expect(sandboxRepository.updateWhere).toHaveBeenCalledWith(id, {
    updateData: expect.objectContaining({
      state: SandboxState.DESTROYED,
      desiredState: SandboxDesiredState.DESTROYED,
      name: expect.stringMatching(/^DESTROYED_sandbox_/),
    }),
    whereCondition: {
      pending: false,
      state: SandboxState.STARTED,
      desiredState: SandboxDesiredState.STARTED,
      runnerId,
      snapshot: sandbox.snapshot,
    },
  })
  expect(redisLockProvider.unlockOwned).toHaveBeenCalledWith(key, code)
})

it.each(['probe failed', 'lock expired'])('leaves state intact if %s', async (failure) => {
  const { service, sandboxRepository, redisLockProvider } = setup()
  const get = jest.spyOn(axios, 'get').mockResolvedValue({ data: { state: SandboxState.DESTROYED } })
  if (failure === 'probe failed') get.mockRejectedValue(new Error('runner timeout'))
  if (failure === 'lock expired') redisLockProvider.refreshOwned.mockResolvedValue(false)

  await service.updateState(id, SandboxState.DESTROYED)

  expect(sandboxRepository.updateWhere).not.toHaveBeenCalled()
  expect(redisLockProvider.unlockOwned).toHaveBeenCalledTimes(1)
})

it.each([
  [SandboxStorageBackend.LOCAL, SandboxState.STOPPED],
  [SandboxStorageBackend.COS, SandboxState.DESTROYED],
] as const)('keeps the normal %s %s report path', async (backend, state) => {
  const { service, sandboxRepository, redisLockProvider, runnerService } = setup(backend)

  await service.updateState(id, state)

  expect(sandboxRepository.updateWhere).toHaveBeenCalledWith(
    id,
    expect.objectContaining({
      updateData: expect.objectContaining({ state }),
      whereCondition: { pending: false, state: SandboxState.STARTED, desiredState: SandboxDesiredState.STARTED },
    }),
  )
  expect(redisLockProvider.lock).not.toHaveBeenCalled()
  expect(runnerService.findOne).not.toHaveBeenCalled()
})
