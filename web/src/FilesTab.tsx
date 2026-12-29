import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api, ApiError } from './api'
import { Markdown } from './markdown'
import type { FileContent } from './types'

const size = (n: number) => (n < 1024 ? `${n} B` : `${(n / 1024).toFixed(1)} KB`)

const isImage = (p: string) => /\.(png|jpe?g|gif|webp)$/i.test(p)
const isMarkdown = (p: string) => /\.(md|markdown)$/i.test(p)

/** The workstream's shared folder as .kv rows. Refreshes on the "files" change events (no polling). */
export function FileList({ wsId, selected, onOpen }: { wsId: string; selected: string | null; onOpen: (path: string) => void }) {
  const files = useQuery({
    queryKey: ['workstream', wsId, 'files'],
    queryFn: () => api.files(wsId),
  })
  if (files.isError) return <p className="error">{(files.error as Error).message}</p>
  const list = files.data ?? []
  if (files.isSuccess && !list.some((f) => !f.dir)) return <p className="muted">No files yet.</p>
  return (
    <div className="file-list">
      {list.map((f) => {
        const depth = f.path.split('/').length - 1
        const name = f.path.split('/').pop()
        return (
          <div className="kv" key={f.path} style={{ paddingLeft: depth * 16 }}>
            {f.dir ? (
              <span>▸ {name}/</span>
            ) : (
              <button className={`link-btn${selected === f.path ? ' active' : ''}`} onClick={() => onOpen(f.path)}>
                {name}
              </button>
            )}
            {!f.dir && <span className="num">{size(f.size)}</span>}
          </div>
        )
      })}
    </div>
  )
}

/** Loads one file and shows it with the viewer/editor (etags, comments, markdown). */
export function FileViewer({ wsId, path }: { wsId: string; path: string }) {
  const content = useQuery({
    queryKey: ['workstream', wsId, 'file', path],
    queryFn: () => api.file(wsId, path),
  })
  return (
    <div className="file-view">
      {content.isPending && <p className="muted">Loading…</p>}
      {content.isError && <p className="error">{(content.error as Error).message}</p>}
      {content.data && <FileView key={content.data.path} wsId={wsId} file={content.data} />}
    </div>
  )
}

/** List and viewer side by side (used where there is no dock/main split). */
export function FilesTab({ wsId }: { wsId: string }) {
  const [open, setOpen] = useState<string | null>(null)
  return (
    <div className="files">
      <FileList wsId={wsId} selected={open} onOpen={setOpen} />
      {open === null ? <p className="muted">Select a file.</p> : <FileViewer wsId={wsId} path={open} />}
    </div>
  )
}

function FileView({ wsId, file }: { wsId: string; file: FileContent }) {
  const qc = useQueryClient()
  const [draft, setDraft] = useState<string | null>(null) // non-null while editing
  const [baseEtag, setBaseEtag] = useState(file.etag)
  const [conflict, setConflict] = useState(false)
  const [comment, setComment] = useState('')
  const [sent, setSent] = useState(false)
  const editing = draft !== null
  const canEdit = !file.binary && !file.truncated && !isImage(file.path)

  const save = useMutation({
    mutationFn: () => api.saveFile(wsId, file.path, draft ?? '', baseEtag),
    onSuccess: (r) => {
      setBaseEtag(r.etag)
      setDraft(null)
      setConflict(false)
      qc.invalidateQueries({ queryKey: ['workstream', wsId, 'file'] })
      qc.invalidateQueries({ queryKey: ['workstream', wsId, 'files'] })
    },
    onError: (e) => {
      if (e instanceof ApiError && e.status === 412) {
        setConflict(true)
        // An agent's write to the folder sends no change event, so fetch the
        // current version now rather than trust the cached copy.
        qc.invalidateQueries({ queryKey: ['workstream', wsId, 'file', file.path] })
      }
    },
  })
  const send = useMutation({
    mutationFn: () => api.commentFile(wsId, file.path, comment),
    onSuccess: () => {
      setComment('')
      setSent(true)
    },
  })

  // The file changed under an open editor: flag it before the user saves.
  const changedUnderneath = editing && file.etag !== baseEtag

  return (
    <>
      <p className="muted">
        {file.path} · {size(file.size)}{' '}
        {canEdit && !editing && (
          <button
            className="link-btn"
            onClick={() => {
              setDraft(file.content)
              setBaseEtag(file.etag)
              setConflict(false)
            }}
          >
            Edit
          </button>
        )}
      </p>
      {editing ? (
        <>
          <textarea
            aria-label="File content"
            className="file-editor"
            rows={16}
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
          />
          {(conflict || changedUnderneath) && (
            <p className="error" role="alert">
              This file changed since you opened it. Saving is blocked until you reload the latest version
              (your draft is replaced) or copy your text out.{' '}
              <button
                className="link-btn"
                onClick={async () => {
                  // Fetch the latest from the server; the cached copy may be the stale one.
                  const fresh = await api.file(wsId, file.path)
                  qc.setQueryData(['workstream', wsId, 'file', file.path], fresh)
                  setDraft(fresh.content)
                  setBaseEtag(fresh.etag)
                  setConflict(false)
                }}
              >
                Reload latest
              </button>
            </p>
          )}
          {save.isError && !conflict && <p className="error">{(save.error as Error).message}</p>}
          <button className="btn" disabled={save.isPending || conflict || changedUnderneath} onClick={() => save.mutate()}>
            Save
          </button>{' '}
          <button className="btn" onClick={() => setDraft(null)}>
            Cancel
          </button>
        </>
      ) : isImage(file.path) ? (
        <img className="file-image" src={api.rawFileUrl(wsId, file.path)} alt={file.path} />
      ) : file.binary ? (
        <p className="muted">Binary file, not shown.</p>
      ) : isMarkdown(file.path) ? (
        <Markdown source={file.content} />
      ) : (
        <pre>{file.content}</pre>
      )}
      {file.truncated && <p className="muted">Showing the first part of the file; editing is off.</p>}
      <div className="file-comment">
        <textarea
          aria-label="Comment for the lead"
          rows={2}
          placeholder="Comment for the lead about this file"
          value={comment}
          onChange={(e) => {
            setComment(e.target.value)
            setSent(false)
          }}
        />
        <button className="btn" disabled={!comment.trim() || send.isPending} onClick={() => send.mutate()}>
          Send comment
        </button>
        {sent && <span className="muted"> Sent to the lead.</span>}
        {send.isError && <span className="error"> {(send.error as Error).message}</span>}
      </div>
    </>
  )
}
