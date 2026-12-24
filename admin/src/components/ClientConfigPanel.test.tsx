import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { ClientConfigPanel } from './ClientConfigPanel'
import { eventClientConfig, wilson } from '../utils/clientConfig'

const { api } = vi.hoisted(() => ({ api: { getClientConfig: vi.fn() } }))
vi.mock('../services/api', () => api)

function show(context: Record<string, string> | undefined) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={client}>
      <ClientConfigPanel context={context} appVersion="1.2" />
    </QueryClientProvider>
  )
}

const boot = { client_config_version: '7', client_config_env: 'prod', data_overrides_version: '7', country: 'PH', 'exp.alpha_hp': 'soft', room_id: 'r' }
const ok = {
  status: 'ok',
  version: 7,
  env: 'prod',
  env_reported: true,
  effective: {
    features: [{ id: 'coop', enabled: false, source: '' }],
    overrides: [{ data_type: 'EnemyData', id: 'alien', patch: { hp: 4000 }, source: 'alpha_hp:soft' }],
    notes: ['a note'],
  },
  config: { version: 7 },
}

describe('ClientConfigPanel (APM-29)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getClientConfig.mockResolvedValue(ok)
  })

  it('shows nothing without a config, and asks only when opened', async () => {
    const { container, unmount } = show({ client_config_version: '0' })
    expect(container).toBeEmptyDOMElement()
    unmount()
    show(boot)
    expect(screen.getByText('country PH · experiment alpha_hp:soft')).toBeInTheDocument()
    expect(api.getClientConfig).not.toHaveBeenCalled()
    fireEvent.click(screen.getByRole('button', { name: /Client config v7/ }))
    expect(await screen.findByText('coop')).toBeInTheDocument()
    expect(api.getClientConfig).toHaveBeenCalledWith({ version: '7', env: 'prod', app_version: '1.2', country: 'PH', arm: ['alpha_hp:soft'] })
    expect(screen.getByText('off')).toBeInTheDocument()
    expect(screen.getByText('EnemyData/alien')).toBeInTheDocument()
    expect(screen.getByText('{"hp":4000}')).toBeInTheDocument()
    expect(screen.getByText('experiment alpha_hp:soft')).toBeInTheDocument()
    expect(screen.getByText('a note')).toBeInTheDocument()
    expect(screen.queryByText(/did not apply/)).not.toBeInTheDocument()
  })

  it('says when the client did not apply the overrides', async () => {
    show({ ...boot, data_overrides_version: '0' })
    fireEvent.click(screen.getByRole('button', { name: /Client config/ }))
    expect(await screen.findByText(/did not apply the overrides/)).toBeInTheDocument()
  })

  it('lets the reader choose when the environment is not reported', async () => {
    api.getClientConfig.mockImplementation((r: { env?: string }) =>
      Promise.resolve(r.env ? ok : { status: 'ambiguous', version: 7, env_reported: false, envs: ['prod', 'staging'] })
    )
    show({ client_config_version: '7' })
    fireEvent.click(screen.getByRole('button', { name: /Client config/ }))
    fireEvent.click(await screen.findByRole('button', { name: 'staging' }))
    await waitFor(() => expect(api.getClientConfig).toHaveBeenLastCalledWith(expect.objectContaining({ env: 'staging' })))
    expect(await screen.findByText(/chosen here, not reported/)).toBeInTheDocument()
  })

  it.each([
    [{ status: 'not_found', version: 7, env_reported: false }, /has not published v7/],
    [{ status: 'not_configured', version: 7, env_reported: false }, /OZX_RELEASE_CONFIG_URL/],
  ])('explains %o', async (answer, text) => {
    api.getClientConfig.mockResolvedValue(answer)
    show(boot)
    fireEvent.click(screen.getByRole('button', { name: /Client config/ }))
    expect(await screen.findByText(text)).toBeInTheDocument()
  })

  it('reports a failure', async () => {
    api.getClientConfig.mockRejectedValue(new Error('502'))
    show(boot)
    fireEvent.click(screen.getByRole('button', { name: /Client config/ }))
    expect(await screen.findByText(/Could not read this version/)).toBeInTheDocument()
  })
})

it('eventClientConfig needs a positive version', () => {
  expect(eventClientConfig(undefined, '1')).toBeNull()
  expect(eventClientConfig({ client_config_version: 'x' }, '1')).toBeNull()
  expect(eventClientConfig({ client_config_version: '3' }, '1')?.overridesApplied).toBeUndefined()
})

it('wilson matches known values', () => {
  const [low, high] = wilson(1, 10)
  expect(low).toBeCloseTo(0.0179, 3)
  expect(high).toBeCloseTo(0.4042, 3)
  expect(wilson(0, 0)).toEqual([0, 1])
})
