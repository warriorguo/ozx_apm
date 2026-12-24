import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { FiltersProvider } from '../hooks/useFilters'
import { Experiments } from './Experiments'

const { api } = vi.hoisted(() => ({
  api: {
    getAppVersions: vi.fn(),
    getContextKeys: vi.fn(),
    getContextValues: vi.fn(),
    getSessionHealth: vi.fn(),
    getContextDistribution: vi.fn(),
  },
}))
vi.mock('../services/api', () => api)

function wrapper({ children }: { children: ReactNode }) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return (
    <QueryClientProvider client={client}>
      <FiltersProvider>{children}</FiltersProvider>
    </QueryClientProvider>
  )
}

const row = (value: string, sessions: number, crashed: number) => ({
  value, build_type: 'release', sessions, users: sessions, crashed_sessions: crashed, crashed_users: crashed,
  crash_free_sessions: 1 - crashed / sessions, crash_free_users: 1 - crashed / sessions, anr_sessions: 0, anr_rate: 0,
  exception_sessions: 1, exceptions: 1, exception_session_rate: 1 / sessions, exceptions_per_session: 1 / sessions, crashes_by_type: {},
})

describe('Experiments page (APM-29)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getAppVersions.mockResolvedValue([])
    api.getContextKeys.mockResolvedValue({ keys: ['room_id', 'country', 'exp.alpha_hp', 'exp.'].map((key) => ({ key, count: 1 })) })
    api.getContextValues.mockResolvedValue({ key: 'country', values: [{ value: 'US', count: 2 }, { value: 'PH', count: 1 }] })
    api.getSessionHealth.mockResolvedValue({ group_by: '', crash_types: [], truncated: false, rows: [row('control', 100, 2), row('soft', 100, 5), row('', 7, 0)] })
    api.getContextDistribution.mockImplementation((_k: string, metric: string) =>
      Promise.resolve({
        rows: metric === 'fps'
          ? [{ value: 'control', p05: 30, p50: 58 }, { value: 'soft', p05: 28, p50: 55.5 }]
          : [{ value: 'control', rate: 0.5 }],
      })
    )
  })

  it('compares the arms, with differences to the baseline', async () => {
    render(<Experiments />, { wrapper })
    const table = await screen.findByRole('table', { name: 'Comparison' })
    expect(api.getSessionHealth).toHaveBeenCalledWith({ kind: 'key', key: 'exp.alpha_hp' }, ['native', 'java', 'oom', 'killed'], expect.anything())
    expect(within(table).getByText('2.00%')).toBeInTheDocument()
    expect(within(table).getByText('5.00%')).toBeInTheDocument()
    expect(await within(table).findByText('55.5')).toBeInTheDocument()
    expect(await within(table).findByText('0.50')).toBeInTheDocument()
    expect(screen.getByText(/Not shown: 7 sessions/)).toBeInTheDocument()
    expect(within(screen.getByLabelText('Compare')).getAllByRole('option').map((o) => o.textContent)).toEqual(['Experiment alpha_hp', 'Countries'])

    fireEvent.change(screen.getByLabelText('Baseline'), { target: { value: 'control' } })
    expect(within(table).getByText('+3.00 pp')).toBeInTheDocument()
    expect(within(table).getByText('-2.5')).toBeInTheDocument()
  })

  it('narrows to a country, and compares countries', async () => {
    render(<Experiments />, { wrapper })
    await screen.findByRole('table', { name: 'Comparison' })
    await within(screen.getByLabelText('Country')).findByText('PH')
    fireEvent.change(screen.getByLabelText('Country'), { target: { value: 'PH' } })
    await waitFor(() => expect(api.getSessionHealth).toHaveBeenLastCalledWith(expect.anything(), expect.anything(), expect.objectContaining({ ctx: ['country:PH'] })))
    await waitFor(() => expect(api.getContextDistribution).toHaveBeenCalledWith('exp.alpha_hp', 'fps', expect.objectContaining({ ctx: ['country:PH'] })))
    fireEvent.change(screen.getByLabelText('Compare'), { target: { value: 'country' } })
    await waitFor(() => expect(api.getSessionHealth).toHaveBeenLastCalledWith({ kind: 'key', key: 'country' }, expect.anything(), expect.not.objectContaining({ ctx: expect.anything() })))
    expect(screen.queryByLabelText('Country')).not.toBeInTheDocument()
  })

  it('asks for one build type', async () => {
    render(<Experiments />, { wrapper })
    await screen.findByRole('table', { name: 'Comparison' })
    fireEvent.change(screen.getByLabelText('Build type'), { target: { value: 'all' } })
    expect(await screen.findByText(/Choose one build type/)).toBeInTheDocument()
  })

  it('says how to report when there is nothing', async () => {
    api.getContextKeys.mockResolvedValue({ keys: [{ key: 'room_id', count: 1 }] })
    render(<Experiments />, { wrapper })
    expect(await screen.findByText(/No experiment or country/)).toBeInTheDocument()
    expect(api.getSessionHealth).not.toHaveBeenCalled()
  })
})
