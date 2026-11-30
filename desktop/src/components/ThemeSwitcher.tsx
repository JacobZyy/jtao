import { memo, useEffect, useRef, useState } from 'react'

const THEME_STORAGE_KEY = 'jtao.theme.v1'

interface ThemeOption {
  id: string
  label: string
  group: 'system' | 'light' | 'dark'
}

const THEME_OPTIONS: readonly ThemeOption[] = [
  { id: 'system', label: '跟随系统', group: 'system' },
  { id: 'light', label: 'Light', group: 'light' },
  { id: 'silk', label: 'Silk', group: 'light' },
  { id: 'nord', label: 'Nord', group: 'light' },
  { id: 'lofi', label: 'Lofi', group: 'light' },
  { id: 'winter', label: 'Winter', group: 'light' },
  { id: 'corporate', label: 'Corporate', group: 'light' },
  { id: 'cupcake', label: 'Cupcake', group: 'light' },
  { id: 'dark', label: 'Dark', group: 'dark' },
  { id: 'dim', label: 'Dim', group: 'dark' },
  { id: 'night', label: 'Night', group: 'dark' },
  { id: 'dracula', label: 'Dracula', group: 'dark' },
  { id: 'sunset', label: 'Sunset', group: 'dark' },
  { id: 'coffee', label: 'Coffee', group: 'dark' },
  { id: 'abyss', label: 'Abyss', group: 'dark' },
]

const VALID_THEME_IDS = new Set(THEME_OPTIONS.map(option => option.id))

function readStoredTheme(): string {
  try {
    const saved = window.localStorage.getItem(THEME_STORAGE_KEY)
    if (saved && VALID_THEME_IDS.has(saved)) {
      return saved
    }
  } catch {
    // Ignore storage access errors in restricted webviews.
  }
  return 'system'
}

function applyThemeToDocument(themeId: string) {
  if (themeId === 'system') {
    delete document.documentElement.dataset.theme
  } else {
    document.documentElement.dataset.theme = themeId
  }
  try {
    window.localStorage.setItem(THEME_STORAGE_KEY, themeId)
  } catch {
    // Ignore storage write errors.
  }
}

export const ThemeSwitcher = memo(function ThemeSwitcher() {
  const [theme, setTheme] = useState<string>(readStoredTheme)
  const detailsRef = useRef<HTMLDetailsElement>(null)

  useEffect(() => {
    applyThemeToDocument(theme)
  }, [theme])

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

  const activeOption = THEME_OPTIONS.find(option => option.id === theme) ?? THEME_OPTIONS[0]

  function selectTheme(nextId: string) {
    setTheme(nextId)
    if (detailsRef.current) {
      detailsRef.current.open = false
    }
  }

  return (
    <details ref={detailsRef} className="dropdown dropdown-end">
      <summary className="btn btn-xs btn-ghost gap-1.5" title="切换主题">
        <span
          className="grid shrink-0 grid-cols-2 gap-0.5 rounded-sm border border-base-content/15 bg-base-100 p-0.5"
          aria-hidden="true"
        >
          <span className="h-1.5 w-1.5 rounded-full bg-base-content" />
          <span className="h-1.5 w-1.5 rounded-full bg-primary" />
          <span className="h-1.5 w-1.5 rounded-full bg-secondary" />
          <span className="h-1.5 w-1.5 rounded-full bg-accent" />
        </span>
        <span className="hidden sm:inline">{activeOption.label}</span>
      </summary>

      <div className="dropdown-content z-40 mt-2 max-h-80 w-52 overflow-y-auto rounded-box border border-base-300 bg-base-100 p-1.5 shadow-lg">
        <ul className="menu menu-sm gap-0.5 p-0">
          {THEME_OPTIONS.map(option => {
            const selected = option.id === theme
            return (
              <li key={option.id}>
                <button
                  type="button"
                  className={`flex items-center justify-between gap-2 ${selected ? 'menu-active' : ''}`}
                  onClick={() => selectTheme(option.id)}
                >
                  <span className="flex items-center gap-2">
                    {option.id === 'system' ? (
                      <span
                        className="inline-flex h-4 w-6 items-center justify-center rounded-sm border border-base-300 bg-base-200 font-mono text-[10px]"
                        aria-hidden="true"
                      >
                        OS
                      </span>
                    ) : (
                      <span
                        data-theme={option.id}
                        className="grid h-4 w-6 shrink-0 grid-cols-2 gap-0.5 rounded-sm border border-base-content/15 bg-base-100 p-0.5"
                        aria-hidden="true"
                      >
                        <span className="rounded-xs bg-base-content" />
                        <span className="rounded-xs bg-primary" />
                        <span className="rounded-xs bg-secondary" />
                        <span className="rounded-xs bg-accent" />
                      </span>
                    )}
                    <span>{option.label}</span>
                  </span>
                  {selected ? <span className="font-mono text-xs">✓</span> : null}
                </button>
              </li>
            )
          })}
        </ul>
      </div>
    </details>
  )
})
