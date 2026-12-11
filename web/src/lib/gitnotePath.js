// GitNote file paths are raw (unencoded) repo paths everywhere in the UI.
// Encode only when putting a path into a URL, and decode exactly once when
// reading one back out of the location.

export function safeDecodeURIComponent(value) {
  try {
    return decodeURIComponent(value)
  } catch {
    return value
  }
}

// Raw repo path -> URL path (each segment encoded once).
export function encodePathSegments(path) {
  return path.split('/').map(encodeURIComponent).join('/')
}

// URL path (as in window.location.pathname) -> raw repo path segments.
export function decodePathSegments(urlPath) {
  return urlPath.split('/').filter(Boolean).map(safeDecodeURIComponent)
}
