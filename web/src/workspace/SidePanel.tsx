import type { ReactNode } from 'react'
import { ChatPanel } from './ChatPanel'

/** A chat kept beside another panel, so the main view stays in place while you talk (#55). */
export function SidePanel({ wsId, children }: { wsId: string; children: ReactNode }) {
  return (
    <div className="with-side">
      <div className="side-main">{children}</div>
      <aside className="side-chat" aria-label="Side chat">
        <ChatPanel wsId={wsId} />
      </aside>
    </div>
  )
}
