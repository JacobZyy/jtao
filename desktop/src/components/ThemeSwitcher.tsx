import { Fragment, memo, useEffect, useRef, useState } from 'react'

const THEME_STORAGE_KEY = 'jtao.theme.v1'

interface ThemeOption {
  id: string
  label: string
}

interface ThemeSection {
  key: string
  title?: string
  options: readonly ThemeOption[]
}

const THEME_SECTIONS: readonly ThemeSection[] = [
  {
    key: 'system',
    options: [{ id: 'system', label: '跟随系统' }],
  },
  {
    key: 'eyecare-light',
    title: '护眼浅色',
    options: [
      { id: 'latte', label: 'Catppuccin Latte' },
      { id: 'everforest-light', label: 'Everforest Light' },
      { id: 'rose-pine-dawn', label: 'Rosé Pine Dawn' },
      { id: 'solarized-light', label: 'Solarized Light' },
      { id: 'caramellatte', label: 'Caramel Latte' },
      { id: 'garden', label: 'Garden' },
      { id: 'silk', label: 'Silk' },
      { id: 'nord', label: 'Nord' },
    ],
  },
  {
    key: 'eyecare-dark',
    title: '护眼暗色',
    options: [
      { id: 'frappe', label: 'Catppuccin Frappé' },
      { id: 'macchiato', label: 'Catppuccin Macchiato' },
      { id: 'mocha', label: 'Catppuccin Mocha' },
      { id: 'everforest-dark', label: 'Everforest Dark' },
      { id: 'rose-pine-moon', label: 'Rosé Pine Moon' },
      { id: 'solarized-dark', label: 'Solarized Dark' },
      { id: 'dim', label: 'Dim' },
    ],
  },
  {
    key: 'classic',
    title: '经典主题',
    options: [
      { id: 'light', label: 'Light' },
      { id: 'lofi', label: 'Lofi' },
      { id: 'winter', label: 'Winter' },
      { id: 'corporate', label: 'Corporate' },
      { id: 'cupcake', label: 'Cupcake' },
      { id: 'dark', label: 'Dark' },
      { id: 'night', label: 'Night' },
      { id: 'dracula', label: 'Dracula' },
      { id: 'sunset', label: 'Sunset' },
      { id: 'coffee', label: 'Coffee' },
      { id: 'abyss', label: 'Abyss' },
    ],
  },
]

const THEME_BY_ID = new Map<string, ThemeOption>(
  THEME_SECTIONS.flatMap(section => section.options.map(option => [option.id, option] as const)),
)

function readStoredTheme(): string {
  try {
    const saved = window.localStorage.getItem(THEME_STORAGE_KEY)
    if (saved && THEME_BY_ID.has(saved)) {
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

  const activeOption = THEME_BY_ID.get(theme) ?? THEME_SECTIONS[0].options[0]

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
        <span className="hidden max-w-32 truncate sm:inline">{activeOption.label}</span>
      </summary>

      <div className="dropdown-content z-40 mt-2 max-h-96 w-60 overflow-y-auto rounded-box border border-base-300 bg-base-100 p-1.5 shadow-lg">
        <ul className="menu menu-sm gap-0.5 p-0">
          {THEME_SECTIONS.map(section => (
            <Fragment key={section.key}>
              {section.title ? (
                <li className="menu-title px-2 pt-2 pb-1 text-[11px] font-medium tracking-wide">
                  {section.title}
                </li>
              ) : null}
              {section.options.map(option => {
                const selected = option.id === theme
                return (
                  <li key={option.id}>
                    <button
                      type="button"
                      className={`flex items-center justify-between gap-2 ${selected ? 'menu-active' : ''}`}
                      onClick={() => selectTheme(option.id)}
                    >
                      <span className="flex min-w-0 items-center gap-2">
                        {option.id === 'system' ? (
                          <span
                            className="inline-flex h-4 w-6 shrink-0 items-center justify-center rounded-sm border border-base-300 bg-base-200 font-mono text-[10px]"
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
                        <span className="truncate">{option.label}</span>
                      </span>
                      {selected ? <span className="shrink-0 font-mono text-xs">✓</span> : null}
                    </button>
                  </li>
                )
              })}
            </Fragment>
          ))}
        </ul>
      </div>
    </details>
  )
})
