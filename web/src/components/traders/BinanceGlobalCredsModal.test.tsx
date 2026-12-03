import { act, cleanup, render, screen } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { api } from '../../lib/api'
import type { BinanceCredentialsView } from '../../types'
import { BinanceGlobalCredsModal } from './BinanceGlobalCredsModal'

vi.mock('../../lib/api', () => ({
  api: {
    listBinanceCredentials: vi.fn(),
    getBinanceCredentialsAffectedTraders: vi.fn(),
    testBinanceCredentials: vi.fn(),
  },
}))

afterEach(() => {
  cleanup()
  vi.useRealTimers()
})

it('refreshes the stored login state while open without probing Binance', async () => {
  vi.useFakeTimers()
  const record: BinanceCredentialsView = {
    label: 'default',
    binance_user_id: 'fixture',
    masked_p20t: '***',
    masked_csrf_token: '***',
    last_validated_at: '2026-12-03T01:10:06Z',
    last_status: 'valid',
    last_error: '',
    created_at: '',
    updated_at: '',
  }
  vi.mocked(api.listBinanceCredentials)
    .mockResolvedValueOnce([record])
    .mockResolvedValue([{ ...record, last_status: 'expired' }])
  vi.mocked(api.getBinanceCredentialsAffectedTraders).mockResolvedValue(['one'])
  const modal = render(<BinanceGlobalCredsModal isOpen onClose={vi.fn()} />)
  await act(async () => {})
  expect(screen.getByText('有效')).toBeVisible()
  await act(async () => vi.advanceTimersByTimeAsync(30_000).then(() => {}))
  expect(screen.getByText('已过期')).toBeVisible()
  modal.rerender(<BinanceGlobalCredsModal isOpen={false} onClose={vi.fn()} />)
  await act(async () => vi.advanceTimersByTimeAsync(30_000).then(() => {}))
  expect(api.listBinanceCredentials).toHaveBeenCalledTimes(2)
  expect(api.getBinanceCredentialsAffectedTraders).toHaveBeenCalledOnce()
  expect(api.testBinanceCredentials).not.toHaveBeenCalled()
})
