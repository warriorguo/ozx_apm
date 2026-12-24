import { useState } from 'react'
import { useClientConfig } from '../hooks/useApi'
import { eventClientConfig } from '../utils/clientConfig'
import { formatDateTime } from '../utils/format'

function Source({ source }: { source: string }) {
  return <td className="py-0.5 text-gray-500 align-top">{source ? `experiment ${source}` : 'config'}</td>
}

// The switches and values a client ran with (APM-29), from the config version
// in the event's context. Read from ozx_release when opened.
export function ClientConfigPanel({ context, appVersion }: { context?: Record<string, string>; appVersion: string }) {
  const event = eventClientConfig(context, appVersion)
  const [open, setOpen] = useState(false)
  // Chosen here when the event does not say its environment and several have the version.
  const [env, setEnv] = useState<string>()
  const request = { ...(event?.request ?? { version: '', app_version: '', arm: [] }) }
  if (!request.env && env) request.env = env
  const { data, isLoading, isError } = useClientConfig(request, open && !!event)
  if (!event) return null

  const about = [event.request.country ? `country ${event.request.country}` : 'country not known', ...event.request.arm.map((a) => `experiment ${a}`)]
  const effective = data?.effective
  return (
    <div className="mt-2 text-xs" data-testid="client-config">
      <button type="button" aria-expanded={open} onClick={() => setOpen((v) => !v)} className="text-blue-600 hover:underline">
        {open ? '▾' : '▸'} Client config v{event.request.version}
      </button>{' '}
      <span className="text-gray-500">{about.join(' · ')}</span>
      {open && (
        <div className="mt-2 pl-4 space-y-2 text-gray-700">
          {isLoading ? (
            <p className="text-gray-500">Loading...</p>
          ) : isError || !data ? (
            <p className="text-red-600">Could not read this version from ozx_release.</p>
          ) : data.status === 'not_configured' ? (
            <p>The server has no ozx_release address (OZX_RELEASE_CONFIG_URL).</p>
          ) : data.status === 'not_found' ? (
            <p>
              ozx_release has not published v{data.version}
              {request.env ? ` to ${request.env}` : ''}.
            </p>
          ) : data.status === 'ambiguous' ? (
            <p>
              The event does not say its environment, and several have v{data.version}:{' '}
              {(data.envs ?? []).map((e) => (
                <button key={e} type="button" onClick={() => setEnv(e)} className="mr-2 text-blue-600 hover:underline">
                  {e}
                </button>
              ))}
            </p>
          ) : effective ? (
            <>
              <p className="text-gray-500">
                {data.env}
                {!data.env_reported && ' (not reported; the only environment with this version)'}
                {!!env && !event.request.env && ' (chosen here, not reported)'}
                {data.published_at && ` · published ${formatDateTime(data.published_at)}`}
              </p>
              {effective.features.length === 0 ? (
                <p>No switches set: every feature had the build&apos;s default.</p>
              ) : (
                <table aria-label="Feature switches">
                  <tbody>
                    {effective.features.map((f) => (
                      <tr key={f.id}>
                        <td className="pr-4 py-0.5 font-mono">{f.id}</td>
                        <td className={`pr-4 py-0.5 ${f.enabled ? 'text-green-700' : 'text-red-700'}`}>{f.enabled ? 'on' : 'off'}</td>
                        <Source source={f.source} />
                      </tr>
                    ))}
                  </tbody>
                </table>
              )}
              {effective.overrides.length === 0 ? (
                <p>No data overrides for this client.</p>
              ) : (
                <>
                  {event.overridesApplied === false && (
                    <p className="text-amber-700">The client reported that it did not apply the overrides of this version.</p>
                  )}
                  {event.overridesApplied === undefined && (
                    <p className="text-gray-500">The client did not report whether it applied these overrides.</p>
                  )}
                  <table aria-label="Data overrides" className={event.overridesApplied === false ? 'line-through text-gray-400' : ''}>
                    <tbody>
                      {effective.overrides.map((o, i) => (
                        <tr key={i}>
                          <td className="pr-4 py-0.5 font-mono align-top">
                            {o.data_type}/{o.id}
                          </td>
                          <td className="pr-4 py-0.5 font-mono break-all">{JSON.stringify(o.patch)}</td>
                          <Source source={o.source} />
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </>
              )}
              {effective.notes.map((n) => (
                <p key={n} className="text-amber-700">
                  {n}
                </p>
              ))}
              <details>
                <summary className="text-gray-500 cursor-pointer">Whole config as published</summary>
                <pre className="mt-1 bg-gray-50 p-2 rounded overflow-auto max-h-64 font-mono">{JSON.stringify(data.config, null, 2)}</pre>
              </details>
            </>
          ) : null}
        </div>
      )}
    </div>
  )
}
