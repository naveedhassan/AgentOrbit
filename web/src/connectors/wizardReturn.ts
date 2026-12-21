/**
 * The round trip from the New-workstream wizard to the Connectors page and back. The wizard
 * saves what was typed before following a Connect link to /connectors?return=wizard; the page
 * then shows "Back to the new workstream", which goes back to where the wizard was opened with
 * router state that tells App to open the wizard again. The reopened wizard takes the draft and
 * checks the factory's connectors afresh.
 */

const KEY = 'agentorbit.wizardDraft'

export interface WizardDraft {
  factory: string
  title: string
  goal: string
  repo: string
  autonomy: string
  /** The path the wizard was open over, to go back to. */
  from: string
}

/** Router state of the Back link: App opens the wizard when it sees it. */
export const REOPEN_WIZARD = { newWorkstream: true }

export const CONNECT_FROM_WIZARD = '/connectors?return=wizard'

export function saveWizardDraft(d: WizardDraft) {
  try {
    sessionStorage.setItem(KEY, JSON.stringify(d))
  } catch {
    /* storage unavailable: the wizard reopens empty */
  }
}

/** The saved draft, if any, without removing it. */
export function peekWizardDraft(): WizardDraft | null {
  try {
    const raw = sessionStorage.getItem(KEY)
    return raw ? (JSON.parse(raw) as WizardDraft) : null
  } catch {
    return null
  }
}

/** The saved draft, removed so it fills only one wizard. */
export function takeWizardDraft(): WizardDraft | null {
  const d = peekWizardDraft()
  try {
    sessionStorage.removeItem(KEY)
  } catch {
    /* ignore */
  }
  return d
}
