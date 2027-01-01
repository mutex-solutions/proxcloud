import { useEffect, useState } from 'react'
import { Link } from 'react-router-dom'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { useOperation, type PanelProps } from './operation'
import type { Review, VersionChange } from './client'

function Names({title, names}: {title: string; names: string[]}) {
  return names.length ? <div><h4 className="font-medium">{title}</h4>
    <ul className="list-disc pl-5">{names.map(n => <li key={n} className="break-all">{n}</li>)}</ul></div> : null
}
const versions = (list: VersionChange[]) => list.map(c => `${c.name}: version ${c.restored}, was ${c.recorded || 'not recorded'}`)

// One page with what the restore changed and who has access, and one confirmation for all of it.
export function ReviewPanel(props: PanelProps & {refresh: () => void; initial?: Review}) {
  const {info, refresh} = props
  const {run, busy, notice} = useOperation(props)
  const [review, setReview] = useState(props.initial)
  const [name, setName] = useState('')
  const offered = info.state === 'review' && info.canReview === true
  useEffect(() => { if (offered) void run(c => c.review(info), setReview) }, [offered, run, info])
  const same = review && !(review.lostSecrets.length + review.changedSecrets.length + review.unknownSecrets.length + review.lostKeys.length + review.changedKeys.length + review.unknownKeys.length)
  return <section className="max-w-2xl space-y-3 rounded-md border p-4 text-sm" aria-label="Vault review">
    <h2 className="text-base font-semibold">Managed Vault is closed after a restore.</h2>
    <p>Your operator put this location back to an earlier backup. All application logins and sessions have ended. {offered ? 'Check the lists below, then open Vault for this project again.' : 'A Vault administrator of this project must review it before it opens again. If you are one and see no review here, this location is switched off at the moment: ask your platform operator.'}</p>
    {review && !review.usable && <p>The backup does not have a complete Vault for this project, so there is nothing to open. Remove this Vault below. When it is gone, you can enable a new, empty one.</p>}
    {review?.usable && <>
      <h3 className="font-semibold">Secrets and keys</h3>
      {same && <p>All secrets and keys are as the project recorded them.</p>}
      <Names title="Lost: written after the backup" names={[...review.lostSecrets, ...review.lostKeys.map(k => `${k} (Transit key)`)]} />
      <Names title="Back at another version" names={[...versions(review.changedSecrets), ...versions(review.changedKeys).map(k => `${k} (Transit key)`)]} />
      <Names title="Unknown: in the backup, but not recorded in this project" names={[...review.unknownSecrets, ...review.unknownKeys.map(k => `${k} (Transit key)`)]} />
      {review.unknownSecrets.length + review.unknownKeys.length > 0 && <p>Unknown names stay in quarantine: nobody can read or use them until an administrator releases them.</p>}
      <h3 className="font-semibold">People with access to this Vault</h3>
      <ul className="list-disc pl-5">{review.members.map(m => <li key={m.id} className="break-all">{m.name}: {[m.canRead && 'read', m.canWrite && 'write', m.canAdmin && 'administer'].filter(Boolean).join(', ')}</li>)}</ul>
      <p>The restore can have brought back somebody whose access you had removed. <Link className="underline" to={`/p/${info.pid}/org/members`}>Remove them</Link> before you go on, then check the status again.</p>
      <Names title="Application logins that have ended: make new ones" names={review.endedLogins} />
      <form className="space-y-3" onSubmit={e => { e.preventDefault(); void run(c => c.confirmReview(info, review, name), refresh) }}>
        <label className="grid gap-1 font-medium">These people may have access, and I accept the changes above. Type the project name to confirm
          <Input autoComplete="off" value={name} onChange={e => setName(e.target.value)} />
        </label>
        <Button type="submit" disabled={busy || !name}>Open Vault</Button>
      </form>
    </>}
    <Button variant="outline" disabled={busy} onClick={refresh}>Check status</Button>
    <p role="status">{busy ? 'Contacting Vault…' : notice}</p>
  </section>
}

// Names that a restore brought and that the project did not know.
export function Quarantine({names, canAdmin, release}: {names: string[]; canAdmin: boolean; release: (name: string) => void}) {
  const [chosen, choose] = useState('')
  if (!names.length) return null
  return <div className="space-y-2 rounded-md border p-4 text-sm" role="group" aria-label="Quarantine">
    <h3 className="font-medium">In quarantine after a restore</h3>
    <p>These names were in the backup, but not recorded in this project. You may have deleted them. Nobody can read or use them.</p>
    <ul className="space-y-1">{names.map(n => <li key={n} className="flex flex-wrap items-center gap-2 break-all"><code>{n}</code>
      {canAdmin && (chosen === n ? <><Button size="sm" onClick={() => {choose(''); release(n)}}>Confirm release of {n}</Button><Button size="sm" variant="outline" onClick={() => choose('')}>Cancel</Button></>
        : <Button size="sm" variant="outline" onClick={() => choose(n)}>Release…</Button>)}</li>)}</ul>
  </div>
}
