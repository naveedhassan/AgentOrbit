import { useEffect, useRef, useState } from 'react'
import { Link, useNavigate, useParams } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api, ApiError } from '../api'
import type { BlueprintGraph as Graph, FactoryConnector, FactoryListItem, FactoryProblem, FactoryVersion, GraphStage } from '../types'

/**
 * Factories page (/factories, /factories/:id): list, create, duplicate and import factories,
 * and edit a factory's draft as files. Built-in factories are read-only (duplicate to edit).
 * The server parses and validates; the page never parses YAML. The blueprint view is a small
 * list renderer (no diagram library), fed by the graph the server computes.
 */
export function FactoriesPage() {
  const { id } = useParams()
  return (
    <div className="factories">
      <FactoryList selected={id} />
      {id ? <FactoryEditor key={id} id={id} /> : <p className="muted">Select a factory, or create one.</p>}
    </div>
  )
}

const NAME_HINT = 'letters, digits, - or _'

export function FactoryList({ selected }: { selected?: string }) {
  const qc = useQueryClient()
  const nav = useNavigate()
  const list = useQuery({ queryKey: ['factories', 'all'], queryFn: api.factoryList })
  const [name, setName] = useState('')
  const [file, setFile] = useState<File | null>(null)
  const done = (r: { factory: FactoryListItem }) => {
    setName('')
    setFile(null)
    qc.invalidateQueries({ queryKey: ['factories'] })
    nav(`/factories/${r.factory.name}`)
  }
  const create = useMutation({ mutationFn: (from?: string) => api.createFactory(name.trim(), from), onSuccess: done })
  const imp = useMutation({ mutationFn: () => api.importFactory(file as File, name.trim() || undefined), onSuccess: done })
  const err = create.error ?? imp.error

  return (
    <aside className="factory-list">
      <h2>Factories</h2>
      {list.isLoading && <p className="muted">Loading...</p>}
      {list.isError && <p className="error">Could not load factories.</p>}
      <ul className="plain">
        {list.data?.map((f) => (
          <li key={f.id} className={f.name === selected || f.id === selected ? 'factory-item on' : 'factory-item'}>
            <Link to={`/factories/${f.name}`}>
              <b>{f.title}</b> <span className="num">{f.name}</span>
            </Link>
            <div className="chips">
              {f.built_in && <span className="badge">built-in</span>}
              {f.published_n > 0 ? <span className="chip">published v{f.published_n}</span> : <span className="chip">unpublished</span>}
              {f.draft_n > 0 && (
                <span className={f.draft_problems > 0 ? 'chip warn' : 'chip'}>
                  draft v{f.draft_n}
                  {f.draft_problems > 0 && ` · ${f.draft_problems} problems`}
                </span>
              )}
              <button
                type="button"
                className="link-btn"
                disabled={!name.trim() || create.isPending}
                title={name.trim() ? `Duplicate as ${name.trim()}` : 'Type a new name below first'}
                onClick={() => create.mutate(f.name)}
              >
                Duplicate
              </button>
            </div>
          </li>
        ))}
      </ul>
      <div className="field">
        <label>
          New name
          <input value={name} onChange={(e) => setName(e.target.value)} placeholder={NAME_HINT} />
        </label>
        <div className="actions">
          <button type="button" className="btn" disabled={!name.trim() || create.isPending} onClick={() => create.mutate(undefined)}>
            New
          </button>
          <label className="btn g file-pick">
            Import zip
            <input type="file" accept=".zip,application/zip" aria-label="Factory zip" onChange={(e) => setFile(e.target.files?.[0] ?? null)} />
          </label>
          {file && (
            <button type="button" className="btn" disabled={imp.isPending} onClick={() => imp.mutate()}>
              Import {file.name}
            </button>
          )}
        </div>
        <p className="muted">Duplicate uses the name typed here. Import uses it too, or the zip's file name.</p>
        {err && <p className="error">{(err as Error).message}</p>}
      </div>
    </aside>
  )
}

/** Line jump request: bumped on every click so the same line can be jumped to twice. */
type Jump = { path: string; line: number; seq: number }

export function FactoryEditor({ id }: { id: string }) {
  const qc = useQueryClient()
  const list = useQuery({ queryKey: ['factories', 'all'], queryFn: api.factoryList })
  const rec = list.data?.find((f) => f.name === id || f.id === id)
  const version = useQuery({ queryKey: ['factories', id, 'current'], queryFn: () => api.factoryVersion(id, 'current') })
  const [open, setOpen] = useState<string | null>(null)
  const [problems, setProblems] = useState<FactoryProblem[] | null>(null)
  const [graph, setGraph] = useState<Graph | null | undefined>(undefined)
  const [jump, setJump] = useState<Jump | null>(null)
  const v = version.data
  // The version says so itself; the list may still be loading (or failed),
  // and a built-in must never be editable in the meantime.
  const builtIn = Boolean(v?.built_in || rec?.built_in)

  // A fresh version (after save, delete or reload) resets the validation view.
  useEffect(() => {
    if (v) {
      setProblems(v.problems)
      setGraph(v.graph)
    }
  }, [v])

  const refresh = (nv?: FactoryVersion) => {
    if (nv) qc.setQueryData(['factories', id, 'current'], nv)
    qc.invalidateQueries({ queryKey: ['factories', 'all'] })
  }
  const validate = useMutation({
    mutationFn: () => api.validateFactory(id),
    onSuccess: (r) => {
      setProblems(r.problems)
      setGraph(r.graph)
    },
  })
  const publish = useMutation({
    mutationFn: () => api.publishFactory(id),
    onSuccess: (nv) => {
      refresh(nv)
      qc.invalidateQueries({ queryKey: ['factories'] })
    },
  })

  if (version.isLoading) return <p className="muted">Loading...</p>
  if (version.isError || !v) return <p className="error">Could not load this factory.</p>
  const shown = problems ?? v.problems
  const isDraft = v.status === 'draft'
  const paths = Object.keys(v.files).sort()

  return (
    <section className="factory-editor">
      <div className="top">
        <span>
          {rec?.title ?? id} · {isDraft ? `draft v${v.n}` : `published v${v.n}`}
        </span>
        {builtIn && <span className="badge">built-in · duplicate to edit</span>}
        <span className="actions">
          <button type="button" className="btn g" onClick={() => validate.mutate()} disabled={validate.isPending}>
            Validate
          </button>
          <button
            type="button"
            className="btn"
            disabled={builtIn || !isDraft || shown.length > 0 || publish.isPending}
            title={shown.length > 0 ? 'Fix the problems first' : !isDraft ? 'Nothing to publish' : undefined}
            onClick={() => publish.mutate()}
          >
            Publish
          </button>
          <a className="btn g" href={api.factoryExportUrl(id, 'current')} download>
            Export zip
          </a>
        </span>
      </div>
      {publish.isError && <p className="error">{(publish.error as Error).message}</p>}
      <div className="factory-body">
        <FileTree
          id={id}
          version={v}
          paths={paths}
          readOnly={builtIn}
          selected={open}
          onOpen={(p) => setOpen(p)}
          onChanged={(nv, p) => {
            refresh(nv)
            setOpen(p)
          }}
        />
        <div>
          {open && v.files[open] !== undefined ? (
            <FileTextEditor
              key={open}
              id={id}
              path={open}
              content={v.files[open]}
              etag={v.etags[open]}
              readOnly={builtIn}
              jumpLine={jump && jump.path === open ? jump : null}
              onSaved={refresh}
              onReload={() => version.refetch()}
            />
          ) : (
            <p className="muted">Select a file.</p>
          )}
          <ValidationPanel
            problems={shown}
            onJump={(p) => {
              if (!p.path || v.files[p.path] === undefined) return
              setOpen(p.path)
              setJump({ path: p.path, line: p.line, seq: Date.now() })
            }}
          />
          <FactoryConnectors version={v} />
          <BlueprintGraph graph={graph === undefined ? v.graph : graph} />
        </div>
      </div>
    </section>
  )
}

export function FileTree(props: {
  id: string
  version: FactoryVersion
  paths: string[]
  readOnly: boolean
  selected: string | null
  onOpen: (path: string) => void
  onChanged: (v: FactoryVersion, open: string | null) => void
}) {
  const { id, version, paths, readOnly, selected, onOpen, onChanged } = props
  const [newPath, setNewPath] = useState('')
  const add = useMutation({
    mutationFn: () => api.saveFactoryFile(id, newPath.trim(), '', null),
    onSuccess: (r) => {
      setNewPath('')
      onChanged(r.version, r.path)
    },
  })
  const rename = useMutation({
    mutationFn: async ({ from, to }: { from: string; to: string }) => {
      await api.saveFactoryFile(id, to, version.files[from], null)
      return api.deleteFactoryFile(id, from)
    },
    onSuccess: (r, { to }) => onChanged(r.version, to),
  })
  const remove = useMutation({
    mutationFn: (p: string) => api.deleteFactoryFile(id, p, version.etags[p]),
    onSuccess: (r) => onChanged(r.version, null),
  })
  const err = add.error ?? rename.error ?? remove.error
  return (
    <div className="file-list" aria-label="Files">
      <ul className="plain">
        {paths.map((p) => (
          <li key={p} className={p === selected ? 'row on' : 'row'}>
            <button type="button" className="link-btn mono" onClick={() => onOpen(p)}>
              {p}
            </button>
            {!readOnly && (
              <span>
                <button
                  type="button"
                  className="link-btn"
                  aria-label={`Rename ${p}`}
                  onClick={() => {
                    const to = window.prompt('New path', p)
                    if (to && to !== p) rename.mutate({ from: p, to })
                  }}
                >
                  Rename
                </button>{' '}
                <button
                  type="button"
                  className="link-btn"
                  aria-label={`Delete ${p}`}
                  onClick={() => {
                    if (window.confirm(`Delete ${p}?`)) remove.mutate(p)
                  }}
                >
                  Delete
                </button>
              </span>
            )}
          </li>
        ))}
      </ul>
      {!readOnly && (
        <div className="actions">
          <input aria-label="New file path" value={newPath} placeholder="workers/name/worker.md" onChange={(e) => setNewPath(e.target.value)} />
          <button type="button" className="btn" disabled={!newPath.trim() || add.isPending} onClick={() => add.mutate()}>
            Add file
          </button>
        </div>
      )}
      {err && <p className="error">{(err as Error).message}</p>}
    </div>
  )
}

/** Textarea editor with the FilesTab etag pattern: a stale save is refused (409) and flagged. */
export function FileTextEditor(props: {
  id: string
  path: string
  content: string
  etag: string
  readOnly: boolean
  jumpLine: Jump | null
  onSaved: (v: FactoryVersion) => void
  onReload: () => Promise<unknown>
}) {
  const { id, path, content, etag, readOnly, jumpLine, onSaved, onReload } = props
  const [text, setText] = useState(content)
  const [baseEtag, setBaseEtag] = useState(etag)
  const [edited, setEdited] = useState(false)
  const [conflict, setConflict] = useState(false)
  const ref = useRef<HTMLTextAreaElement>(null)
  // The file changed on the server (another editor saved) while this one has edits.
  const changedUnderneath = edited && etag !== baseEtag

  // Without local edits, follow the server's copy.
  useEffect(() => {
    if (!edited) {
      setText(content)
      setBaseEtag(etag)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [content, etag])

  useEffect(() => {
    if (!jumpLine || !ref.current) return
    const lines = text.split('\n')
    const n = Math.max(1, Math.min(jumpLine.line || 1, lines.length))
    const start = lines.slice(0, n - 1).reduce((acc, l) => acc + l.length + 1, 0)
    const el = ref.current
    el.focus()
    el.setSelectionRange(start, start + lines[n - 1].length)
    el.scrollTop = (n - 1) * 18 - el.clientHeight / 3
    // Only a new jump request moves the caret, not edits.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [jumpLine?.seq])

  const save = useMutation({
    mutationFn: () => api.saveFactoryFile(id, path, text, baseEtag),
    onSuccess: (r) => {
      setBaseEtag(r.etag)
      setEdited(false)
      setConflict(false)
      onSaved(r.version)
    },
    onError: (e) => {
      if (e instanceof ApiError && e.status === 409) setConflict(true)
    },
  })

  return (
    <div className="fileview">
      <p className="muted mono">{path}</p>
      <textarea
        ref={ref}
        aria-label="File content"
        className="file-editor"
        rows={18}
        value={text}
        readOnly={readOnly}
        onChange={(e) => {
          setText(e.target.value)
          setEdited(true)
        }}
      />
      {(conflict || changedUnderneath) && (
        <p className="error" role="alert">
          This file changed since you opened it. Saving is blocked until you reload the latest version (your edits are
          replaced) or copy your text out.{' '}
          <button
            type="button"
            className="link-btn"
            onClick={async () => {
              const fresh = (await onReload()) as { data?: FactoryVersion } | undefined
              const fv = fresh?.data
              if (fv && fv.files[path] !== undefined) {
                setText(fv.files[path])
                setBaseEtag(fv.etags[path])
              }
              setEdited(false)
              setConflict(false)
            }}
          >
            Reload latest
          </button>
        </p>
      )}
      {save.isError && !conflict && <p className="error">{(save.error as Error).message}</p>}
      {!readOnly && (
        <div className="actions">
          <button type="button" className="btn" disabled={!edited || save.isPending || conflict || changedUnderneath} onClick={() => save.mutate()}>
            Save
          </button>
          {edited && <span className="muted">Unsaved changes</span>}
        </div>
      )}
    </div>
  )
}

export function ValidationPanel({ problems, onJump }: { problems: FactoryProblem[]; onJump: (p: FactoryProblem) => void }) {
  return (
    <div className="validation" aria-label="Problems">
      <h3>Problems</h3>
      {problems.length === 0 ? (
        <p className="ck">No problems.</p>
      ) : (
        <ul className="plain">
          {problems.map((p, i) => (
            <li key={i}>
              <button type="button" className="link-btn problem" onClick={() => onJump(p)}>
                <span className="mono">
                  {p.path || 'factory'}
                  {p.line > 0 && `:${p.line}`}
                </span>{' '}
                {p.message}
              </button>
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}

/** `a`, `b` and `c` as code. */
function Codes({ names }: { names: string[] }) {
  return (
    <>
      {names.map((n, i) => (
        <span key={n}>
          {i > 0 && (i === names.length - 1 ? ' and ' : ', ')}
          <code>{n}</code>
        </span>
      ))}
    </>
  )
}

/**
 * The catalog MCP servers the factory's agents may call (x-agentorbit.connectors, plus remote
 * mcpServers names as optional), each required or optional. Names missing from the connectors
 * catalog are flagged, and remote mcpServers entries get a note that their url and headers are unused.
 */
export function FactoryConnectors({ version }: { version: FactoryVersion }) {
  const list: FactoryConnector[] = version.connectors ?? []
  const unknown = new Set(version.unknown_connectors ?? [])
  const legacy = version.legacy_mcp_warnings ?? []
  const missingRequired = list.filter((c) => c.required && unknown.has(c.name)).map((c) => c.name)
  const missingOptional = list.filter((c) => !c.required && unknown.has(c.name)).map((c) => c.name)
  const isAre = (n: string[]) => (n.length === 1 ? "isn't" : "aren't")
  return (
    <div className="validation factory-connectors" aria-label="Connectors">
      <h3>Connectors</h3>
      {list.length === 0 ? (
        <p className="muted">
          None: agents get only AgentOrbit&apos;s own tools. List catalog servers under <code>x-agentorbit.connectors</code>{' '}
          (for example <code>github: required</code>).
        </p>
      ) : (
        <ul className="plain">
          {list.map((c) => (
            <li key={c.name} className="chips" data-testid={`factory-connector-${c.name}`}>
              <code>{c.name}</code>
              <span className={c.required ? 'chip a' : 'chip'}>{c.required ? 'required' : 'optional'}</span>
              {unknown.has(c.name) && <span className="chip warn">not in the catalog</span>}
            </li>
          ))}
        </ul>
      )}
      {missingRequired.length > 0 && (
        <p className="note" role="note">
          <Codes names={missingRequired} /> {isAre(missingRequired)} in the <Link to="/connectors">connectors catalog</Link>.
          Workstreams from this factory can&apos;t start until an admin adds {missingRequired.length === 1 ? 'it' : 'them'}.
        </p>
      )}
      {missingOptional.length > 0 && (
        <p className="note" role="note">
          <Codes names={missingOptional} /> {isAre(missingOptional)} in the <Link to="/connectors">connectors catalog</Link>.
          Agents run without {missingOptional.length === 1 ? 'it' : 'them'}.
        </p>
      )}
      {legacy.map((w) => (
        <p key={w} className="note" role="note">
          {w}
        </p>
      ))}
    </div>
  )
}

/** Read-only blueprint view: each scope's stages as boxes in order, edges labelled with `when`, gates marked. */
export function BlueprintGraph({ graph }: { graph: Graph | null }) {
  if (!graph) return <p className="muted">No blueprint: the lead plans the work freely.</p>
  const scope = (name: string) => {
    const stages = graph.stages.filter((s) => s.scope === name)
    const starts = graph.edges.filter((e) => e.scope === name && e.from === 'start')
    return (
      <div className="bp-scope">
        <div className="bp-node bp-term">start → {starts.map((e) => e.to + (e.when ? ` (${e.when})` : '')).join(', ')}</div>
        {stages.map((s) => (
          <StageBox key={s.name} s={s} />
        ))}
        <div className="bp-node bp-term">end</div>
      </div>
    )
  }
  const StageBox = ({ s }: { s: GraphStage }) => {
    const out = graph.edges.filter((e) => e.scope === s.scope && e.from === s.name)
    const gates = graph.gates.filter((g) => g.stage === s.name)
    return (
      <div className="bp-node" data-testid={`stage-${s.name}`}>
        <b>{s.displayName || s.name}</b> <span className="num">{s.worker}</span>{' '}
        <span className="badge">{s.nested ? 'scope' : s.inline ? 'inline' : 'child run'}</span>
        {gates.map((g) => (
          <div key={g.name} className="bp-gate" title={g.prompt}>
            gate {g.name}
            {g.when ? ` when ${g.when}` : ''} → {g.outputs}
          </div>
        ))}
        {s.nested && scope(s.name)}
        <ul className="plain bp-edges">
          {out.map((e, i) => (
            <li key={i}>
              → {e.to}
              {e.when && <span className="muted"> when {e.when}</span>}
            </li>
          ))}
        </ul>
      </div>
    )
  }
  return (
    <div className="blueprint" aria-label="Blueprint">
      <h3>Blueprint</h3>
      {scope('')}
    </div>
  )
}
