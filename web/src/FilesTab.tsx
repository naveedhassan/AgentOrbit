import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { api } from './api'

const size = (n: number) => (n < 1024 ? `${n} B` : `${(n / 1024).toFixed(1)} KB`)

/** Browse the workstream's shared folder. Agents write there without any change
 *  event, so the list is refetched while the tab is open. */
export function FilesTab({ wsId }: { wsId: string }) {
  const [open, setOpen] = useState<string | null>(null)
  const files = useQuery({
    queryKey: ['workstream', wsId, 'files'],
    queryFn: () => api.files(wsId),
    refetchInterval: 5000,
  })
  const content = useQuery({
    queryKey: ['workstream', wsId, 'file', open],
    queryFn: () => api.file(wsId, open ?? ''),
    enabled: open !== null,
  })

  if (files.isError) return <p className="error">{(files.error as Error).message}</p>
  const list = files.data ?? []
  if (files.isSuccess && !list.some((f) => !f.dir)) return <p className="muted">No files yet.</p>

  return (
    <div className="files">
      <ul className="plain file-list">
        {list.map((f) => {
          const depth = f.path.split('/').length - 1
          const name = f.path.split('/').pop()
          return (
            <li key={f.path} style={{ paddingLeft: depth * 14 }}>
              {f.dir ? (
                <span className="muted">{name}/</span>
              ) : (
                <button className={`link-btn${open === f.path ? ' active' : ''}`} onClick={() => setOpen(f.path)}>
                  {name}
                </button>
              )}{' '}
              {!f.dir && <span className="muted">{size(f.size)}</span>}
            </li>
          )
        })}
      </ul>
      <div className="file-view">
        {open === null && <p className="muted">Select a file.</p>}
        {open !== null && content.isPending && <p className="muted">Loading…</p>}
        {content.isError && <p className="error">{(content.error as Error).message}</p>}
        {content.data && (
          <>
            <p className="muted">
              {content.data.path} · {size(content.data.size)}
            </p>
            {content.data.binary ? (
              <p className="muted">Binary file, not shown.</p>
            ) : (
              <pre>{content.data.content}</pre>
            )}
            {content.data.truncated && <p className="muted">Showing the first part of the file.</p>}
          </>
        )}
      </div>
    </div>
  )
}
