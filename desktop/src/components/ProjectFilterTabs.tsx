import { memo, useCallback, useEffect, useRef, useState } from 'react'
import type { WorkspaceSummary } from '../types/overview'

interface ProjectFilterTabsProps {
  workspaces: readonly WorkspaceSummary[]
  effectiveProject: string
  totalCount: number
  projectCounts: ReadonlyMap<string, number>
  onSelectProject: (projectPath: string) => void
}

const SCROLL_STEP_PX = 180

export const ProjectFilterTabs = memo(function ProjectFilterTabs({
  workspaces,
  effectiveProject,
  totalCount,
  projectCounts,
  onSelectProject,
}: ProjectFilterTabsProps) {
  const tablistRef = useRef<HTMLDivElement>(null)
  const moreRef = useRef<HTMLDetailsElement>(null)
  const [canScrollLeft, setCanScrollLeft] = useState(false)
  const [canScrollRight, setCanScrollRight] = useState(false)

  const activeWorkspaces: WorkspaceSummary[] = []
  const idleWorkspaces: WorkspaceSummary[] = []
  for (const ws of workspaces) {
    const count = projectCounts.get(ws.path) ?? 0
    if (count > 0 || ws.path === effectiveProject) {
      activeWorkspaces.push(ws)
    } else {
      idleWorkspaces.push(ws)
    }
  }

  const activeKeysSignature = activeWorkspaces.map(ws => ws.path).join('\0')

  const updateScrollBounds = useCallback(() => {
    const el = tablistRef.current
    if (!el) {
      setCanScrollLeft(false)
      setCanScrollRight(false)
      return
    }
    setCanScrollLeft(el.scrollLeft > 1)
    setCanScrollRight(el.scrollLeft + el.clientWidth < el.scrollWidth - 1)
  }, [])

  // Close the "更多" dropdown on outside click or Escape key.
  useEffect(() => {
    function handleOutsideClick(event: MouseEvent) {
      const el = moreRef.current
      if (el && el.open && !el.contains(event.target as Node)) {
        el.open = false
      }
    }
    function handleEscape(event: KeyboardEvent) {
      if (event.key === 'Escape' && moreRef.current?.open) {
        moreRef.current.open = false
      }
    }
    document.addEventListener('mousedown', handleOutsideClick)
    document.addEventListener('keydown', handleEscape)
    return () => {
      document.removeEventListener('mousedown', handleOutsideClick)
      document.removeEventListener('keydown', handleEscape)
    }
  }, [])

  // Keep overflow scroll indicators synced with scroll position, container width, and visible tabs.
  useEffect(() => {
    const el = tablistRef.current
    if (!el) {
      return
    }

    updateScrollBounds()

    const handleScroll = () => updateScrollBounds()
    el.addEventListener('scroll', handleScroll, { passive: true })

    const observer =
      typeof ResizeObserver !== 'undefined'
        ? new ResizeObserver(() => updateScrollBounds())
        : null
    observer?.observe(el)

    return () => {
      el.removeEventListener('scroll', handleScroll)
      observer?.disconnect()
    }
  }, [activeKeysSignature, totalCount, updateScrollBounds])

  // Convert vertical wheel motion to horizontal scroll when active tabs overflow.
  useEffect(() => {
    const el = tablistRef.current
    if (!el) {
      return
    }

    function handleWheel(event: WheelEvent) {
      const current = tablistRef.current
      if (!current || current.scrollWidth <= current.clientWidth + 1) {
        return
      }
      if (Math.abs(event.deltaY) > Math.abs(event.deltaX)) {
        event.preventDefault()
        current.scrollLeft += event.deltaY
      }
    }

    el.addEventListener('wheel', handleWheel, { passive: false })
    return () => {
      el.removeEventListener('wheel', handleWheel)
    }
  }, [])

  // Ensure the currently selected tab is scrolled into view when selection changes.
  useEffect(() => {
    const el = tablistRef.current
    if (!el) {
      return
    }
    const selectedTab = el.querySelector<HTMLElement>('[aria-selected="true"]')
    selectedTab?.scrollIntoView({ behavior: 'smooth', block: 'nearest', inline: 'nearest' })
  }, [effectiveProject, activeKeysSignature])

  function scrollTabsBy(delta: number) {
    tablistRef.current?.scrollBy({ left: delta, behavior: 'smooth' })
  }

  function handleSelectFromMore(projectPath: string) {
    if (moreRef.current) {
      moreRef.current.open = false
    }
    onSelectProject(projectPath)
  }

  return (
    <div className="flex items-stretch border-b border-base-300/80">
      <div className="relative min-w-0 flex-1">
        <div
          ref={tablistRef}
          role="tablist"
          aria-label="按项目筛选"
          className="tabs tabs-border tabs-sm flex-nowrap overflow-x-auto overflow-y-hidden [scrollbar-width:none] [&::-webkit-scrollbar]:hidden"
        >
          <button
            type="button"
            role="tab"
            aria-selected={effectiveProject === 'all'}
            className={`tab shrink-0 flex-nowrap gap-1.5 whitespace-nowrap font-mono text-xs ${
              effectiveProject === 'all'
                ? 'tab-active font-medium text-base-content'
                : 'text-base-content/65'
            }`}
            onClick={() => onSelectProject('all')}
          >
            <span>全部项目</span>
            <span className="tabular-nums opacity-65">{totalCount}</span>
          </button>

          {activeWorkspaces.map(ws => {
            const selected = effectiveProject === ws.path
            const tabCount = projectCounts.get(ws.path) ?? 0
            return (
              <button
                key={ws.path}
                type="button"
                role="tab"
                aria-selected={selected}
                title={ws.path}
                className={`tab shrink-0 flex-nowrap gap-1.5 whitespace-nowrap font-mono text-xs ${
                  selected
                    ? 'tab-active font-medium text-base-content'
                    : tabCount === 0
                      ? 'text-base-content/40'
                      : 'text-base-content/65'
                }`}
                onClick={() => onSelectProject(ws.path)}
              >
                <span>{ws.label}</span>
                <span className="tabular-nums opacity-65">{tabCount}</span>
              </button>
            )
          })}
        </div>

        {canScrollLeft ? (
          <div className="pointer-events-none absolute inset-y-0 left-0 flex items-center bg-gradient-to-r from-base-200 via-base-200/90 to-transparent pr-4">
            <button
              type="button"
              aria-label="向左滚动项目标签"
              className="pointer-events-auto btn btn-ghost btn-xs h-6 min-h-0 px-1 text-base-content/65 hover:text-base-content"
              onClick={() => scrollTabsBy(-SCROLL_STEP_PX)}
            >
              ‹
            </button>
          </div>
        ) : null}

        {canScrollRight ? (
          <div className="pointer-events-none absolute inset-y-0 right-0 flex items-center bg-gradient-to-l from-base-200 via-base-200/90 to-transparent pl-4">
            <button
              type="button"
              aria-label="向右滚动项目标签"
              className="pointer-events-auto btn btn-ghost btn-xs h-6 min-h-0 px-1 text-base-content/65 hover:text-base-content"
              onClick={() => scrollTabsBy(SCROLL_STEP_PX)}
            >
              ›
            </button>
          </div>
        ) : null}
      </div>

      {idleWorkspaces.length > 0 ? (
        <details ref={moreRef} className="dropdown dropdown-end shrink-0 pl-1">
          <summary
            className="inline-flex h-full cursor-pointer list-none items-center gap-1 rounded-field px-2 font-mono text-xs whitespace-nowrap text-base-content/55 transition-colors hover:text-base-content [&::-webkit-details-marker]:hidden"
            title="查看暂无工单的其他项目"
          >
            <span>更多</span>
            <span className="tabular-nums opacity-65">{idleWorkspaces.length}</span>
            <svg
              className="h-3 w-3 opacity-65"
              viewBox="0 0 16 16"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.75"
              aria-hidden="true"
            >
              <path d="M4 6l4 4 4-4" strokeLinecap="round" strokeLinejoin="round" />
            </svg>
          </summary>

          <div className="dropdown-content z-10 mt-1.5 max-h-72 w-64 overflow-y-auto rounded-box border border-base-300 bg-base-100 p-1.5 shadow-lg">
            <ul className="menu menu-sm gap-0.5 p-0">
              <li className="menu-title px-2 pt-1 pb-1 text-[11px] font-medium tracking-wide">
                暂无工单的项目（{idleWorkspaces.length}）
              </li>
              {idleWorkspaces.map(ws => (
                <li key={ws.path}>
                  <button
                    type="button"
                    title={ws.path}
                    className="flex items-center justify-between gap-2 font-mono text-xs"
                    onClick={() => handleSelectFromMore(ws.path)}
                  >
                    <span className="truncate">{ws.label}</span>
                    <span className="shrink-0 tabular-nums opacity-55">0</span>
                  </button>
                </li>
              ))}
            </ul>
          </div>
        </details>
      ) : null}
    </div>
  )
})
