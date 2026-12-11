import { useLocation } from 'react-router-dom'
import GitNoteLayout from '../components/GitNoteLayout'
import { decodePathSegments } from '../lib/gitnotePath'

export default function GitNoteRoute() {
  const { pathname } = useLocation()
  // Decode the URL segments exactly once into a raw repo path.
  const path = decodePathSegments(pathname.replace(/^\/gitnote\/?/, ''))
  return <GitNoteLayout initialPath={path} />
}
