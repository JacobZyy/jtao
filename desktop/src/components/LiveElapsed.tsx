import { memo, useEffect, useState } from 'react'
import { computeLiveElapsedMs, formatDurationMs } from '../utils/format'

interface LiveElapsedProps {
  startedAt?: string
  baseElapsedMs?: number
  active: boolean
  prefix?: string
}

export const LiveElapsed = memo(function LiveElapsed({
  startedAt,
  baseElapsedMs = 0,
  active,
  prefix = '',
}: LiveElapsedProps) {
  const [nowMs, setNowMs] = useState(() => Date.now())

  useEffect(() => {
    if (!active || !startedAt) {
      return
    }
    setNowMs(Date.now())
    const timer = window.setInterval(() => {
      setNowMs(Date.now())
    }, 1000)
    return () => {
      window.clearInterval(timer)
    }
  }, [active, startedAt])

  const elapsedMs = active ? computeLiveElapsedMs(startedAt, baseElapsedMs, nowMs) : baseElapsedMs
  return (
    <span className="font-mono tabular-nums">
      {prefix}
      {formatDurationMs(elapsedMs)}
    </span>
  )
})
