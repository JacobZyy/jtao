import { startTransition, useCallback, useEffect, useState } from 'react'
import { fetchOverview, resolveBackendOrigin } from '../bridge/runtime'
import type { OverviewSnapshot } from '../types/overview'

export type ConnectionState = 'connecting' | 'live' | 'error'

export interface OverviewStreamState {
  snapshot: OverviewSnapshot | null
  connection: ConnectionState
  bootstrapError: string | null
  refresh: (options?: { syncRemote?: boolean }) => Promise<void>
}

export function useOverviewStream(): OverviewStreamState {
  const [snapshot, setSnapshot] = useState<OverviewSnapshot | null>(null)
  const [connection, setConnection] = useState<ConnectionState>('connecting')
  const [bootstrapError, setBootstrapError] = useState<string | null>(null)

  const refresh = useCallback(async (options?: { syncRemote?: boolean }) => {
    const next = await fetchOverview(options)
    setBootstrapError(null)
    startTransition(() => {
      setSnapshot(next)
    })
  }, [])

  useEffect(() => {
    let active = true
    let source: EventSource | null = null

    async function connect() {
      try {
        const [origin, initial] = await Promise.all([resolveBackendOrigin(), fetchOverview()])
        if (!active) {
          return
        }
        setBootstrapError(null)
        startTransition(() => {
          setSnapshot(initial)
        })

        source = new EventSource(`${origin}/api/events`)
        source.addEventListener('open', () => {
          if (active) {
            setConnection('live')
          }
        })
        source.addEventListener('overview', event => {
          if (!active) {
            return
          }
          setConnection('live')
          try {
            const parsed = JSON.parse((event as MessageEvent<string>).data) as OverviewSnapshot
            startTransition(() => {
              setSnapshot(parsed)
            })
          } catch {
            // Keep prior snapshot when a malformed frame arrives.
          }
        })
        source.addEventListener('error', () => {
          if (active) {
            setConnection('error')
          }
        })
      } catch (err) {
        if (!active) {
          return
        }
        setConnection('error')
        setBootstrapError(err instanceof Error ? err.message : '无法连接到本地 jtao 服务')
      }
    }

    void connect()

    return () => {
      active = false
      source?.close()
    }
  }, [])

  return { snapshot, connection, bootstrapError, refresh }
}
