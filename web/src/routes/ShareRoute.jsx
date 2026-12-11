import { useLocation, useParams } from 'react-router-dom'
import ShareNoteLayout from '../components/ShareNoteLayout'
import { decodePathSegments } from '../lib/gitnotePath'

export default function ShareRoute() {
  const params = useParams()
  const { pathname } = useLocation()
  // /share/:token/<path>: decode the path segments exactly once into a raw repo path.
  const filePath = decodePathSegments(pathname).slice(2).join('/') || null
  return <ShareNoteLayout token={params.token} filePath={filePath} />
}
