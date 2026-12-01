/*
 * Copyright 2025 Daytona Platforms Inc.
 * SPDX-License-Identifier: AGPL-3.0
 */

import { SandboxWorkspaceRecoveryOperationStore } from './sandbox-workspace-recovery-operation.store'

const sandboxId = '11111111-1111-4111-8111-111111111111'
const operationId = '22222222-2222-4222-8222-222222222222'
const ownerRunnerId = '33333333-3333-4333-8333-333333333333'
const volumeId = '44444444-4444-4444-8444-444444444444'
const input = {
  operationId,
  ownerRunnerId,
  workspace: {
    volumeId,
    mountPath: '/workspace' as const,
    subpath: `sandboxes/${sandboxId}/workspace`,
  },
}
const result = {
  outcome: 'recovered' as const,
  operationId,
  sandboxId,
  externalId: sandboxId,
  ownerRunnerId,
  status: 'running' as const,
  workspace: input.workspace,
}

function redisHarness(evalResults: number[] = []) {
  const redis = {
    get: jest.fn(),
    eval: jest.fn().mockImplementation(async () => evalResults.shift() ?? 1),
  }
  return { redis, store: new SandboxWorkspaceRecoveryOperationStore(redis as never) }
}

describe('SandboxWorkspaceRecoveryOperationStore', () => {
  it('returns null when an operation has not been recorded', async () => {
    const { redis, store } = redisHarness()
    redis.get.mockResolvedValue(null)

    await expect(store.get(sandboxId, operationId)).resolves.toBeNull()
  })

  it('reads the active operation ID for a sandbox', async () => {
    const { redis, store } = redisHarness()
    redis.get.mockResolvedValue(operationId)

    await expect(store.getActive(sandboxId)).resolves.toBe(operationId)
    expect(redis.get).toHaveBeenCalledWith(`sandbox-workspace-recovery-active:${sandboxId}`)
  })

  it('loads running, completed, and failed operation records', async () => {
    for (const record of [
      { status: 'running', sandboxId, ...input },
      { status: 'complete', sandboxId, ...input, result },
      { status: 'failed', sandboxId, ...input, errorMessage: 'Runner rejected exact workspace recovery' },
    ]) {
      const { redis, store } = redisHarness()
      redis.get.mockResolvedValue(JSON.stringify(record))

      await expect(store.get(sandboxId, operationId)).resolves.toEqual(record)
    }
  })

  it('rejects a failed record with a non-string errorMessage', async () => {
    const { redis, store } = redisHarness()
    redis.get.mockResolvedValue(JSON.stringify({ status: 'failed', sandboxId, ...input, errorMessage: 42 }))

    await expect(store.get(sandboxId, operationId)).rejects.toThrow(
      'Invalid failed workspace recovery operation record',
    )
  })

  it('atomically marks a running operation failed and compare-and-deletes only matching active lock', async () => {
    const { redis, store } = redisHarness([1])

    await expect(store.fail(sandboxId, operationId, 'Runner rejected exact workspace recovery')).resolves.toBe(true)

    expect(redis.eval).toHaveBeenCalledTimes(1)
    const [luaScript, keyCount, activeKey, opKey, opArg, errArg, ttlArg, sandboxArg] = redis.eval.mock.calls[0]
    expect(keyCount).toBe(2)
    expect(activeKey).toBe(`sandbox-workspace-recovery-active:${sandboxId}`)
    expect(opKey).toBe(`sandbox-workspace-recovery-operation:${sandboxId}:${operationId}`)
    expect(opArg).toBe(operationId)
    expect(errArg).toBe('Runner rejected exact workspace recovery')
    expect(ttlArg).toBe(7 * 24 * 60 * 60)
    expect(sandboxArg).toBe(sandboxId)
    // Verify CAS delete on activeKey and refusal to overwrite completed records
    expect(luaScript).toContain("if record.status == 'complete' then")
    expect(luaScript).toContain("if redis.call('GET', KEYS[1]) == ARGV[1] then redis.call('DEL', KEYS[1]) end")
  })

  it('returns false when fail observes an already completed operation', async () => {
    const { store } = redisHarness([0])

    await expect(store.fail(sandboxId, operationId, 'late error')).resolves.toBe(false)
  })
})
