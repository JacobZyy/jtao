import { memo, useEffect, useRef, useState } from 'react'
import { updateConcurrencyConfig } from '../bridge/runtime'
import type { ConcurrencyStatus } from '../types/overview'

interface ConcurrencyControlProps {
  status?: ConcurrencyStatus
  onUpdated: (next: ConcurrencyStatus) => void
  onError: (message: string) => void
}

const PRESETS: ReadonlyArray<{ label: string; global: number; perWorkspace: number }> = [
  { label: '保守 2/1', global: 2, perWorkspace: 1 },
  { label: '默认 3/2', global: 3, perWorkspace: 2 },
  { label: '高配 5/3', global: 5, perWorkspace: 3 },
  { label: '不限', global: 0, perWorkspace: 0 },
]

function clampNonNegative(raw: string): number {
  const parsed = Number.parseInt(raw, 10)
  if (Number.isNaN(parsed) || parsed < 0) {
    return 0
  }
  return Math.min(parsed, 99)
}

function formatLimit(limit: number): string {
  return limit === 0 ? '∞' : String(limit)
}

export const ConcurrencyControl = memo(function ConcurrencyControl({
  status,
  onUpdated,
  onError,
}: ConcurrencyControlProps) {
  const detailsRef = useRef<HTMLDetailsElement>(null)
  const currentGlobal = status?.maxConcurrentRuns ?? 3
  const currentPerWS = status?.maxConcurrentPerWorkspace ?? 2
  const activeRuns = status?.activeRuns ?? 0
  const queuedRuns = status?.queuedRuns ?? 0

  const [draftGlobal, setDraftGlobal] = useState(currentGlobal)
  const [draftPerWS, setDraftPerWS] = useState(currentPerWS)
  const [saving, setSaving] = useState(false)

  useEffect(() => {
    setDraftGlobal(currentGlobal)
    setDraftPerWS(currentPerWS)
  }, [currentGlobal, currentPerWS])

  useEffect(() => {
    function handleOutsideClick(event: MouseEvent) {
      const el = detailsRef.current
      if (el && el.open && !el.contains(event.target as Node)) {
        el.open = false
      }
    }
    function handleEscape(event: KeyboardEvent) {
      if (event.key === 'Escape' && detailsRef.current?.open) {
        detailsRef.current.open = false
      }
    }
    document.addEventListener('mousedown', handleOutsideClick)
    document.addEventListener('keydown', handleEscape)
    return () => {
      document.removeEventListener('mousedown', handleOutsideClick)
      document.removeEventListener('keydown', handleEscape)
    }
  }, [])

  const dirty = draftGlobal !== currentGlobal || draftPerWS !== currentPerWS
  const dotClass =
    queuedRuns > 0 ? 'status-info' : activeRuns > 0 ? 'status-success' : 'status-neutral'

  async function saveLimits(nextGlobal: number, nextPerWS: number) {
    setSaving(true)
    try {
      const updated = await updateConcurrencyConfig({
        maxConcurrentRuns: nextGlobal,
        maxConcurrentPerWorkspace: nextPerWS,
      })
      onUpdated(updated)
      if (detailsRef.current) {
        detailsRef.current.open = false
      }
    } catch (err) {
      onError(err instanceof Error ? err.message : String(err))
    } finally {
      setSaving(false)
    }
  }

  return (
    <details ref={detailsRef} className="dropdown dropdown-end">
      <summary
        className="btn btn-xs btn-ghost gap-1.5 font-mono tabular-nums"
        title={`执行并发上限：全局 ${formatLimit(currentGlobal)} / 单仓 ${formatLimit(currentPerWS)}`}
      >
        <span className={`status status-xs ${dotClass}`} aria-hidden="true" />
        <span>
          并发 {activeRuns}/{formatLimit(currentGlobal)}
          {queuedRuns > 0 ? ` · 排队 ${queuedRuns}` : ''}
        </span>
      </summary>

      <div className="dropdown-content z-40 mt-2 w-72 rounded-box border border-base-300 bg-base-100 p-3 shadow-lg">
        <div className="mb-2.5 flex items-center justify-between gap-2">
          <span className="text-xs font-semibold">并发执行控制</span>
          <span className="badge badge-xs badge-ghost font-mono tabular-nums">
            执行 {activeRuns} · 排队 {queuedRuns}
          </span>
        </div>

        <form
          className="space-y-2.5"
          onSubmit={event => {
            event.preventDefault()
            void saveLimits(draftGlobal, draftPerWS)
          }}
        >
          <div className="flex items-center justify-between gap-2">
            <div>
              <div className="text-xs font-medium">全局并发上限</div>
              <div className="text-[11px] text-base-content/55">跨仓库同时执行数（0 不限）</div>
            </div>
            <div className="join shrink-0">
              <button
                type="button"
                className="btn btn-xs join-item"
                disabled={saving || draftGlobal <= 0}
                onClick={() => setDraftGlobal(v => Math.max(0, v - 1))}
              >
                -
              </button>
              <input
                type="number"
                min={0}
                max={99}
                aria-label="全局并发上限"
                value={draftGlobal}
                onChange={event => setDraftGlobal(clampNonNegative(event.target.value))}
                className="input input-xs join-item w-12 text-center font-mono tabular-nums"
              />
              <button
                type="button"
                className="btn btn-xs join-item"
                disabled={saving || draftGlobal >= 99}
                onClick={() => setDraftGlobal(v => Math.min(99, v + 1))}
              >
                +
              </button>
            </div>
          </div>

          <div className="flex items-center justify-between gap-2">
            <div>
              <div className="text-xs font-medium">单仓并发上限</div>
              <div className="text-[11px] text-base-content/55">同仓库同时执行数（0 不限）</div>
            </div>
            <div className="join shrink-0">
              <button
                type="button"
                className="btn btn-xs join-item"
                disabled={saving || draftPerWS <= 0}
                onClick={() => setDraftPerWS(v => Math.max(0, v - 1))}
              >
                -
              </button>
              <input
                type="number"
                min={0}
                max={99}
                aria-label="单仓并发上限"
                value={draftPerWS}
                onChange={event => setDraftPerWS(clampNonNegative(event.target.value))}
                className="input input-xs join-item w-12 text-center font-mono tabular-nums"
              />
              <button
                type="button"
                className="btn btn-xs join-item"
                disabled={saving || draftPerWS >= 99}
                onClick={() => setDraftPerWS(v => Math.min(99, v + 1))}
              >
                +
              </button>
            </div>
          </div>

          <div className="flex flex-wrap gap-1 pt-0.5">
            {PRESETS.map(preset => {
              const active = draftGlobal === preset.global && draftPerWS === preset.perWorkspace
              return (
                <button
                  key={preset.label}
                  type="button"
                  disabled={saving}
                  className={`btn btn-xs ${active ? 'btn-neutral' : 'btn-ghost border border-base-300'}`}
                  onClick={() => {
                    setDraftGlobal(preset.global)
                    setDraftPerWS(preset.perWorkspace)
                  }}
                >
                  {preset.label}
                </button>
              )
            })}
          </div>

          <div className="flex items-center justify-between gap-2 border-t border-base-300 pt-2">
            <span className="truncate font-mono text-[10px] text-base-content/50" title={status?.configPath ?? '~/.jtao/config.json'}>
              热更新 · 立即生效
            </span>
            <button
              type="submit"
              className="btn btn-xs btn-primary"
              disabled={saving || !dirty}
            >
              {saving ? <span className="loading loading-spinner loading-xs" /> : null}
              <span>保存生效</span>
            </button>
          </div>
        </form>
      </div>
    </details>
  )
})
