import { useState } from 'react'
import { Button } from '@/components/ui/button'
import type { NativeSession } from './client'
import { useOperation, type PanelProps } from './operation'

export function SessionsPanel(props: PanelProps) {
  const {info} = props
  const {run, busy, notice, setNotice} = useOperation(props)
  const [sessions, setSessions] = useState<NativeSession[]>()
  const [selected, select] = useState<string>()
  if (info.state !== 'ready' || !info.canAdmin) return <p role="status">Vault administration access required.</p>
  const load = () => {
    select(undefined)
    setSessions(undefined)
    void run(c => c.sessions(info), setSessions)
  }
  const revoke = (id: string) => {
    select(undefined)
    void run(c => c.revokeSession(info, id), () => {
      setSessions(rows => rows?.filter(s => s.id !== id))
      setNotice('Session revoked. Other sessions and the login are unchanged.')
    })
  }
  return <section className="max-w-3xl space-y-4" aria-label="Native sessions">
    <h2 className="text-lg font-semibold">Native sessions</h2>
    <p className="text-sm text-muted-foreground">Revoking a session stops one token. To stop a workload from signing in again, revoke its application login.</p>
    <fieldset disabled={busy} className="space-y-4">
      <Button variant="outline" onClick={load}>{sessions ? 'Refresh sessions' : 'List native sessions'}</Button>
      {sessions && (sessions.length === 0 ? <p>No unexpired sessions in this location.</p> : <ul className="divide-y border-y">
        {sessions.map(s => <li key={s.id} className="flex flex-wrap items-center justify-between gap-3 py-3">
          <div className="min-w-0 break-all text-sm">
            <strong>{s.kind === 'app' ? 'Application login' : 'User'}</strong> <code>{s.principal}</code>
            <div>Session <code>{s.id}</code></div>
            <div className="text-muted-foreground">Expires <time dateTime={s.expiresAt}>{new Date(s.expiresAt).toLocaleString()}</time></div>
            {s.blocked && <p className="font-semibold">Blocked. Vault will retry cleanup.</p>}
          </div>
          {selected === s.id ? <div className="space-y-2">
            <p className="text-sm">{s.blocked ? 'Retry cleanup' : 'Revoke this session'} in <code>{info.location}</code>?</p>
            <div className="flex flex-wrap gap-2">
              <Button size="sm" variant="destructive" onClick={() => revoke(s.id)}>{s.blocked ? 'Confirm retry' : 'Confirm revoke'}</Button>
              <Button size="sm" variant="outline" onClick={() => select(undefined)}>Cancel</Button>
            </div>
          </div> : <Button size="sm" variant="outline" aria-label={`${s.blocked ? 'Retry cleanup for' : 'Revoke'} session ${s.id}`}
            onClick={() => { select(s.id); setNotice('') }}>{s.blocked ? 'Retry cleanup…' : 'Revoke…'}</Button>}
        </li>)}
      </ul>)}
    </fieldset>
    <p role="status">{busy ? 'Contacting Vault…' : notice}</p>
  </section>
}
