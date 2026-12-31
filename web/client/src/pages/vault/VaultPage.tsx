import { useCallback, useEffect, useState } from 'react'
import { flushSync } from 'react-dom'
import { Link } from 'react-router-dom'
import { PageHeader } from '@/components/layout/PageHeader'
import { Button } from '@/components/ui/button'
import { useAuth } from '@/lib/auth'
import { config } from '@/lib/config'
import { useProjectId, useProjectServices } from '@/lib/hooks'
import { MOCK_ENABLED } from '@/mocks/enabled'
import { vaultClient, type Overview, type Target } from './client'
import { ConnectPanel } from './ConnectPanel'
import { OverviewFacts } from './OverviewFacts'
import { SecretPanel, TransitPanel } from './panels'
import { vaultBindings } from './bindings'
import { EnablePanel } from './EnablePanel'
import { AppLoginsPanel } from './AppLoginsPanel'
import { SessionsPanel } from './SessionsPanel'
import { RemovePanel } from './RemovePanel'

export default function VaultPage() {
  const pid = useProjectId()
  const services = useProjectServices(pid)
  const auth = useAuth()
  const [chosen, choose] = useState<string | undefined>()
  const bindings = vaultBindings(services.isSuccess ? services.data : [])
  const id = chosen ?? (bindings.length === 1 ? bindings[0].id : '')
  const binding = bindings.find(s => s.id === id)
  return <>
    <PageHeader eyebrow="Platform" title="Managed Vault" description="Store versioned secrets and use non-exportable Transit keys in one project location."
      actions={<Link className="text-sm underline" to="/docs/guides/vault">Vault guide</Link>} />
    {!bindings.length ? <p role="status">No attached Managed Vault location is available.</p> : <div className="space-y-5">
      <label className="grid max-w-md gap-1 text-sm font-medium">Vault location
        <select className="rounded-md border bg-background p-2" value={binding?.id ?? ''} onChange={e => choose(e.target.value)}>
          <option value="">Choose an attached location</option>{bindings.map(s => <option key={s.id} value={s.id}>{s.label}</option>)}
        </select>
      </label>
      {binding && (MOCK_ENABLED || !window.isSecureContext || !auth.isAuthenticated || auth.user?.expired || !auth.user?.access_token || !auth.user.profile.sub
        ? <p role="status">A secure, signed-in customer session is required.</p>
        : <Session key={JSON.stringify([pid, id, binding.location, auth.user.profile.sub, auth.user.profile.sid])}
            target={{pid, serviceId: id, location: binding.location}} token={auth.user.access_token} onDetached={() => void services.refetch()} />)}
    </div>}
  </>
}

// Dropping the subtree drops all drafts/results and aborts outstanding responses. Do not stash them in router or auth state.
function Session({target, token, onDetached}: {target: Target; token: string; onDetached: () => void}) {
  const [cycle, setCycle] = useState(0)
  const [closed, close] = useState(() => document.hidden ? 'Vault closed while the tab was hidden.' : '')
  const lock = useCallback((note: string) => close(note), [])
  useEffect(() => {
    if (closed) return
    const t = window.setTimeout(() => lock('Vault session closed after five minutes. Drafts and results have been cleared.'), 300_000)
    return () => window.clearTimeout(t)
  }, [cycle, closed, lock])
  useEffect(() => {
    const hide = () => flushSync(() => lock('Vault closed. Check the location again to continue.'))
    const visibility = () => { if (document.hidden) hide() }
    window.addEventListener('pagehide', hide); document.addEventListener('visibilitychange', visibility)
    return () => { window.removeEventListener('pagehide', hide); document.removeEventListener('visibilitychange', visibility) }
  }, [lock])
  return <div className="space-y-4">
    {closed ? <><p role="status">{closed}</p><Button onClick={() => {close(''); setCycle(n => n+1)}}>Check Vault status</Button></>
      : <Checked key={cycle} target={target} token={token} lock={lock} refresh={() => setCycle(n => n+1)} onDetached={onDetached} />}
  </div>
}

function Checked({target, token, lock, refresh, onDetached}: {target: Target; token: string; lock: (s: string) => void; refresh: () => void; onDetached: () => void}) {
  const {pid, serviceId, location} = target
  const [tab, setTab] = useState<'secrets' | 'keys' | 'connect' | 'apps' | 'sessions' | 'remove'>('secrets')
  const makeClient = useCallback((signal: AbortSignal) => vaultClient(config.apiUrl, {pid, serviceId, location}, token, signal), [pid, serviceId, location, token])
  const [proof, setProof] = useState<{source: typeof makeClient; info: Overview}>()
  const info = proof?.source === makeClient ? proof.info : undefined
  useEffect(() => {
    const controller = new AbortController()
    void makeClient(controller.signal).info().then(v => { if (!controller.signal.aborted) setProof({source: makeClient, info: v}) }, () => {
      if (!controller.signal.aborted) lock('The project API could not verify Vault readiness for this location. No data is available.')
    })
    return () => controller.abort()
  }, [makeClient, lock])
  if (!info) return <p role="status">Checking Vault readiness…</p>
  if (info.state === 'removing') return <section className="max-w-xl space-y-3 rounded-md border p-4" aria-label="Vault removal">
    <h2 className="font-semibold">Managed Vault is being removed.</h2>
    <p className="text-sm">All access has ended. A last backup is taken if the Vault held data, then its namespace is deleted. This takes a few minutes.</p>
    <Button variant="outline" onClick={refresh}>Check status</Button>
  </section>
  const ops = {info, makeClient, lock}
  const remove = <RemovePanel {...ops} refresh={refresh} onDetached={onDetached} />
  if (info.state === 'review') return <div className="space-y-4"><OverviewFacts info={info} /><section className="max-w-xl space-y-3 rounded-md border p-4" aria-label="Vault review">
    <h2 className="font-semibold">Managed Vault is closed after a restore.</h2>
    <p className="text-sm">Your operator put this location back to an earlier backup. All application logins and sessions have ended. The secrets and keys of that backup are kept, but this project needs a review before they can be used again: contact your operator.</p>
    <Button variant="outline" onClick={refresh}>Check status</Button>
  </section>{info.canRemove && remove}</div>
  if (info.state !== 'ready') return <div className="space-y-4"><OverviewFacts info={info} /><EnablePanel info={info} target={target} makeClient={makeClient} lock={lock} refresh={refresh}
    onReady={ready => setProof({source: makeClient, info: ready})} />{info.canRemove && remove}</div>
  return <>
    <div className="flex flex-wrap items-center gap-4 rounded-md border p-4 text-sm"><strong>Vault ready</strong>
      <span>{info.secretCount} / {info.secretLimit} secret paths</span><span>{info.keyCount} / {info.keyLimit} Transit keys</span>
      <Button size="sm" variant="outline" onClick={refresh}>Refresh status</Button>
      <Button size="sm" variant="outline" onClick={() => lock('Vault closed. Drafts and results have been cleared.')}>Close Vault</Button>
    </div>
    <OverviewFacts info={info} />
    <div className="flex flex-wrap gap-2" aria-label="Vault section">{(['secrets','keys','connect','apps','sessions','remove'] as const).filter(t => t === 'remove' ? info.canRemove : t === 'connect' ? info.connection : (t !== 'apps' && t !== 'sessions') || info.canAdmin).map(t => <Button key={t} aria-pressed={tab === t}
      variant={tab === t ? 'default' : 'outline'} onClick={() => setTab(t)}>{t === 'remove' ? 'Remove Vault' : t === 'sessions' ? 'Native sessions' : t === 'apps' ? 'Application logins' : t === 'connect' ? 'Connect' : t === 'keys' ? 'Transit keys' : 'Secrets'}</Button>)}</div>
    {tab === 'remove' ? remove : tab === 'connect' ? <ConnectPanel {...ops} /> : tab === 'sessions' ? <SessionsPanel {...ops} /> : tab === 'apps' ? <AppLoginsPanel {...ops} /> : tab === 'keys' ? <TransitPanel {...ops} /> : <SecretPanel {...ops} />}
  </>
}
