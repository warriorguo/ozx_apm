import type { ClientConfigRequest } from '../types/api'

// Game context keys of the client config (APM-29, OZX-2684), set once at boot.
export const countryKey = 'country'
export const armKeyPrefix = 'exp.' // + experiment id; the value is the arm
const versionKey = 'client_config_version' // "0": no config
const envKey = 'client_config_env' // staging | prod: versions are numbered per environment
const overridesVersionKey = 'data_overrides_version' // the config whose overrides were applied, "0": none

export interface EventClientConfig {
  request: ClientConfigRequest
  // Whether the game applied the overrides; undefined: not reported.
  overridesApplied?: boolean
}

// What an event says about the client config it was sent under; null when it had none.
export function eventClientConfig(context: Record<string, string> | undefined, appVersion: string): EventClientConfig | null {
  const ctx = context ?? {}
  const version = ctx[versionKey]
  if (!/^[1-9]\d{0,8}$/.test(version ?? '')) return null
  const applied = ctx[overridesVersionKey]
  return {
    request: {
      version,
      env: ctx[envKey] || undefined,
      app_version: appVersion,
      country: ctx[countryKey] || undefined,
      arm: Object.keys(ctx)
        .filter((k) => k.startsWith(armKeyPrefix) && k.length > armKeyPrefix.length)
        .sort()
        .map((k) => `${k.slice(armKeyPrefix.length)}:${ctx[k]}`),
    },
    overridesApplied: applied === undefined ? undefined : applied === version,
  }
}

// 95% Wilson interval of a rate of k in n.
export function wilson(k: number, n: number): [number, number] {
  if (n <= 0) return [0, 1]
  const z = 1.96
  const p = k / n
  const d = 1 + (z * z) / n
  const mid = (p + (z * z) / (2 * n)) / d
  const half = (z * Math.sqrt((p * (1 - p)) / n + (z * z) / (4 * n * n))) / d
  return [Math.max(0, mid - half), Math.min(1, mid + half)]
}
