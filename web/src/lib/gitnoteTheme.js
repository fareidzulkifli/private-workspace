import { useEffect, useState } from 'react'

const STORAGE_KEY = 'private-workspace:gitnote-theme'

function readTheme() {
  try {
    const value = window.localStorage.getItem(STORAGE_KEY)
    return value === 'dark' || value === 'light' ? value : 'light'
  } catch {
    return 'light'
  }
}

// GitNote theme (light/dark), remembered across visits in this browser.
export function useGitNoteTheme() {
  const [theme, setTheme] = useState(readTheme)
  useEffect(() => {
    try {
      window.localStorage.setItem(STORAGE_KEY, theme)
    } catch {
      // Storage can be unavailable (e.g. private mode); the theme still works for this visit.
    }
  }, [theme])
  const toggleTheme = () => setTheme(t => (t === 'dark' ? 'light' : 'dark'))
  return [theme, toggleTheme]
}
