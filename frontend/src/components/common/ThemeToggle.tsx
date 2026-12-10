import { useEffect, useState } from 'react'
import AppIcon from './AppIcon'

export type AppTheme = 'light' | 'dark'

const THEME_STORAGE_KEY = 'theme'

// 首次进入时优先复用用户选择，否则遵循操作系统主题。
export const resolveInitialTheme = (savedTheme: string | null, prefersDark: boolean): AppTheme => {
  if (savedTheme === 'light' || savedTheme === 'dark') {
    return savedTheme
  }
  return prefersDark ? 'dark' : 'light'
}

export const getNextTheme = (theme: AppTheme): AppTheme =>
  theme === 'light' ? 'dark' : 'light'

interface ThemeToggleProps {
  /** rail 模式渲染与 68px 主导航一致的 54×48 垂直图文按钮，杜绝与旧样式冲突。 */
  variant?: 'rail' | 'icon'
}

const ThemeToggle = ({ variant = 'icon' }: ThemeToggleProps) => {
  const [theme, setTheme] = useState<AppTheme>(() => {
    if (typeof window === 'undefined') return 'light'
    return resolveInitialTheme(
      window.localStorage.getItem(THEME_STORAGE_KEY),
      window.matchMedia('(prefers-color-scheme: dark)').matches,
    )
  })

  useEffect(() => {
    document.documentElement.setAttribute('data-theme', theme)
    window.localStorage.setItem(THEME_STORAGE_KEY, theme)
  }, [theme])

  const nextTheme = getNextTheme(theme)

  if (variant === 'rail') {
    return (
      <button
        type="button"
        className="v2-rail-btn"
        onClick={() => setTheme(nextTheme)}
        aria-label={`切换到${nextTheme === 'dark' ? '暗色' : '亮色'}模式`}
        title={`切换到${nextTheme === 'dark' ? '暗色' : '亮色'}模式`}
      >
        <span className="v2-rail-icon-wrap">
          <AppIcon name={theme === 'light' ? 'moon' : 'sun'} size={18} />
        </span>
        <span className="v2-rail-label">{theme === 'light' ? '暗色' : '亮色'}</span>
      </button>
    )
  }

  return (
    <button
      type="button"
      className="theme-toggle"
      onClick={() => setTheme(nextTheme)}
      aria-label={`切换到${nextTheme === 'dark' ? '深色' : '浅色'}模式`}
      title={`切换到${nextTheme === 'dark' ? '深色' : '浅色'}模式`}
    >
      <AppIcon name={theme === 'light' ? 'moon' : 'sun'} size={20} />
    </button>
  )
}

export default ThemeToggle
