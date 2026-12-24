import { useState } from 'react'
import { GlobalFilterBar } from '../components/FilterBar'
import { Clipped } from '../components/GroupPicker'
import { useFilters } from '../hooks/useFilters'
import { useContextDistribution, useContextKeys, useContextValues, useSessionHealth } from '../hooks/useApi'
import { formatNumber, formatPercent, requestError } from '../utils/format'
import { armKeyPrefix, countryKey, wilson } from '../utils/clientConfig'
import { defaultCrashTypes, deltaPP } from './Health'

const selectClass = 'px-3 py-1.5 text-sm border border-gray-300 rounded text-gray-900'

function Delta({ children }: { children: string }) {
  return <div className="text-xs text-gray-500">{children}</div>
}

// Crashes, exceptions and frame rate per arm of an experiment, or per country
// (APM-29). Technical metrics only: retention and progress are ozx_analytics'.
export function Experiments() {
  const { queryParams, addContextFilter } = useFilters()
  const [picked, setPicked] = useState('')
  const [country, setCountry] = useState('') // '' = all
  const [baseline, setBaseline] = useState('')

  const { data: keyData, isLoading: keysLoading, isError: keysError } = useContextKeys(queryParams)
  const keys = (keyData?.keys ?? []).map((k) => k.key)
  const experiments = keys.filter((k) => k.startsWith(armKeyPrefix) && k.length > armKeyPrefix.length).sort()
  const choices = keys.includes(countryKey) ? [...experiments, countryKey] : experiments
  const key = choices.includes(picked) ? picked : choices[0] ?? ''
  const byCountry = key === countryKey

  const { data: countryData } = useContextValues(countryKey, queryParams)
  const countries = (countryData?.values ?? []).map((v) => v.value).sort()
  // The country chosen here replaces one of the filter bar (the server ORs values of one key).
  const params =
    country && !byCountry
      ? { ...queryParams, ctx: [...(queryParams.ctx ?? []).filter((c) => !c.startsWith(`${countryKey}:`)), `${countryKey}:${country}`] }
      : queryParams

  // The health rows are per build type, the frame rate is not.
  const mixedBuilds = queryParams.build_type === 'all'
  const queryKey = mixedBuilds ? '' : key
  const health = useSessionHealth({ kind: 'key', key: queryKey }, defaultCrashTypes, params)
  const fps = useContextDistribution(queryKey, 'fps', params)
  const janks = useContextDistribution(queryKey, 'jank_rate', params)

  const rows = (health.data?.rows ?? []).filter((r) => r.value !== '')
  const unset = (health.data?.rows ?? []).filter((r) => r.value === '').reduce((n, r) => n + r.sessions, 0)
  const base = rows.find((r) => r.value === baseline)
  const fpsOf = (value: string) => fps.data?.rows.find((r) => r.value === value)
  const jankOf = (value: string) => janks.data?.rows.find((r) => r.value === value)?.rate
  const pending = (q: { isLoading: boolean; isError: boolean }) => (q.isLoading ? '…' : q.isError ? 'failed' : '-')

  return (
    <div>
      <h1 className="text-2xl font-bold text-gray-900 mb-6">Experiments and countries</h1>
      <GlobalFilterBar />
      {keysLoading ? (
        <div className="text-center py-8 text-gray-500">Loading...</div>
      ) : keysError ? (
        <div className="text-center py-8 text-red-500">Could not load the experiments.</div>
      ) : choices.length === 0 ? (
        <div className="bg-white rounded-lg shadow p-6 text-center text-gray-500 text-sm">
          No experiment or country in this range. The game reports them as the context keys{' '}
          <span className="font-mono">{armKeyPrefix}&lt;experiment&gt;</span> and <span className="font-mono">{countryKey}</span>.
        </div>
      ) : (
        <>
          <div className="bg-white rounded-lg shadow p-4 mb-6 flex flex-wrap items-center gap-4 text-sm text-gray-500">
            <label className="flex items-center gap-2">
              Compare:
              <select aria-label="Compare" value={key} onChange={(e) => { setPicked(e.target.value); setBaseline('') }} className={selectClass}>
                {choices.map((k) => (
                  <option key={k} value={k}>
                    {k === countryKey ? 'Countries' : `Experiment ${k.slice(armKeyPrefix.length)}`}
                  </option>
                ))}
              </select>
            </label>
            {!byCountry && (
              <label className="flex items-center gap-2">
                Country:
                <select aria-label="Country" value={country} onChange={(e) => setCountry(e.target.value)} className={selectClass}>
                  <option value="">All</option>
                  {country && !countries.includes(country) && <option value={country}>{country}</option>}
                  {countries.map((c) => (
                    <option key={c} value={c}>
                      {c}
                    </option>
                  ))}
                </select>
              </label>
            )}
            <label className="flex items-center gap-2">
              Baseline:
              <select aria-label="Baseline" value={base ? baseline : ''} onChange={(e) => setBaseline(e.target.value)} className={selectClass}>
                <option value="">(none)</option>
                {rows.map((r) => (
                  <option key={r.value} value={r.value}>
                    {r.value.slice(0, 60)}
                  </option>
                ))}
              </select>
            </label>
          </div>
          {mixedBuilds ? (
            <div className="bg-white rounded-lg shadow p-6 text-center text-gray-500 text-sm">
              Choose one build type: dev and release builds do not compare.
            </div>
          ) : health.isLoading ? (
            <div className="text-center py-8 text-gray-500">Loading...</div>
          ) : health.isError ? (
            <div className="text-center py-8 text-red-500">{requestError(health.error, 'Could not load the comparison.')}</div>
          ) : rows.length === 0 ? (
            <div className="bg-white rounded-lg shadow p-6 text-center text-gray-500 text-sm">No sessions.</div>
          ) : (
            <div className="bg-white rounded-lg shadow overflow-x-auto">
              <table className="min-w-full text-sm" aria-label="Comparison">
                <thead className="bg-gray-50 text-gray-500 text-xs">
                  <tr>
                    <th className="px-3 py-2 text-left">{byCountry ? 'Country' : 'Arm'}</th>
                    <th className="px-3 py-2 text-right">Sessions</th>
                    <th className="px-3 py-2 text-right">Users</th>
                    <th className="px-3 py-2 text-right" title="Crashed as on the Health page; below: 95% interval">Crashed sessions</th>
                    <th className="px-3 py-2 text-right">ANR rate</th>
                    <th className="px-3 py-2 text-right">Sessions with exceptions</th>
                    <th className="px-3 py-2 text-right">Exceptions / session</th>
                    <th className="px-3 py-2 text-right">FPS p50</th>
                    <th className="px-3 py-2 text-right" title="The slowest 5%">FPS p05</th>
                    <th className="px-3 py-2 text-right">Janks / min</th>
                    <th className="px-3 py-2" />
                  </tr>
                </thead>
                <tbody>
                  {rows.map((r) => {
                    const b = base && base !== r ? base : undefined
                    const crashed = 1 - r.crash_free_sessions
                    const [low, high] = wilson(r.crashed_sessions, r.sessions)
                    const f = fpsOf(r.value)
                    const bf = b && fpsOf(b.value)
                    const jank = jankOf(r.value)
                    const fpsDelta = (v: number, bv: number) => `${v - bv >= 0 ? '+' : ''}${(v - bv).toFixed(1)}`
                    return (
                      <tr key={`${r.value}\u0000${r.build_type}`} className={`border-t border-gray-100 ${base === r ? 'bg-blue-50' : ''}`}>
                        <td className="px-3 py-2 font-mono break-all">
                          <Clipped text={r.value} />
                        </td>
                        <td className="px-3 py-2 text-right">{formatNumber(r.sessions)}</td>
                        <td className="px-3 py-2 text-right">{formatNumber(r.users)}</td>
                        <td className="px-3 py-2 text-right">
                          {formatPercent(crashed)}
                          <div className="text-xs text-gray-400">
                            {formatPercent(low, 1)} – {formatPercent(high, 1)}
                          </div>
                          {b && <Delta>{deltaPP(crashed, 1 - b.crash_free_sessions)}</Delta>}
                        </td>
                        <td className="px-3 py-2 text-right">
                          {formatPercent(r.anr_rate)}
                          {b && <Delta>{deltaPP(r.anr_rate, b.anr_rate)}</Delta>}
                        </td>
                        <td className="px-3 py-2 text-right">
                          {formatPercent(r.exception_session_rate)}
                          {b && <Delta>{deltaPP(r.exception_session_rate, b.exception_session_rate)}</Delta>}
                        </td>
                        <td className="px-3 py-2 text-right">{r.exceptions_per_session.toFixed(2)}</td>
                        <td className="px-3 py-2 text-right">
                          {f ? f.p50.toFixed(1) : pending(fps)}
                          {f && bf && <Delta>{fpsDelta(f.p50, bf.p50)}</Delta>}
                        </td>
                        <td className="px-3 py-2 text-right">
                          {f?.p05 !== undefined ? f.p05.toFixed(1) : pending(fps)}
                          {f?.p05 !== undefined && bf?.p05 !== undefined && <Delta>{fpsDelta(f.p05, bf.p05)}</Delta>}
                        </td>
                        <td className="px-3 py-2 text-right">{jank !== undefined ? jank.toFixed(2) : pending(janks)}</td>
                        <td className="px-3 py-2 text-right">
                          <button
                            type="button"
                            title="Keep this value as a filter on every page"
                            onClick={() => addContextFilter({ key, value: r.value })}
                            className="text-xs text-blue-600 hover:underline"
                          >
                            Filter
                          </button>
                        </td>
                      </tr>
                    )
                  })}
                </tbody>
              </table>
              <p className="px-4 py-2 text-xs text-gray-500">
                {unset > 0 &&
                  `Not shown: ${formatNumber(unset)} sessions with events without this key (${
                    byCountry ? 'country not known' : 'not in the experiment'
                  }, or sent before the config was read at boot; the latter are also counted in their row). `}
                The interval takes sessions as independent; several of one player are not, so it is wider in truth.
                {health.data?.truncated && ' Only the groups with the most sessions are shown.'}
              </p>
            </div>
          )}
        </>
      )}
    </div>
  )
}
