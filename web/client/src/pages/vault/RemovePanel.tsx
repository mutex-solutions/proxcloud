import { useState } from 'react'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { useOperation, type PanelProps } from './operation'

export function RemovePanel(props: PanelProps & {refresh: () => void; onDetached: () => void}) {
  const {info, refresh, onDetached} = props
  const {run, busy, notice} = useOperation(props)
  const [open, setOpen] = useState(false)
  const [name, setName] = useState('')
  if (!info.canRemove) return <p role="status">Vault administration and cloud management access required.</p>
  const unused = info.state === 'disabled'
  return <section className="max-w-xl space-y-3 rounded-md border border-destructive/40 p-4" aria-label="Vault removal">
    <h2 className="font-semibold">{unused ? 'Take Vault off this project' : 'Remove Vault from this location'}</h2>
    <p className="text-sm">{unused ? 'This project has no Vault namespace here. Only your operator can attach the location again.' :
      `This deletes ${info.secretCount} secret paths with all versions and ${info.keyCount} Transit keys. Ciphertext of these keys becomes unreadable. All logins and sessions end at once. This cannot be cancelled.`}</p>
    {!open ? <Button variant="outline" onClick={() => setOpen(true)}>{unused ? 'Detach Vault…' : 'Remove Vault…'}</Button> :
      <form className="space-y-3" onSubmit={e => {
        e.preventDefault()
        void run(c => c.remove(info, name), unused ? onDetached : refresh)
      }}>
        <label className="grid gap-1 text-sm font-medium">Type the project name to confirm
          <Input autoComplete="off" value={name} onChange={e => setName(e.target.value)} />
        </label>
        <div className="flex gap-2">
          <Button type="submit" variant="destructive" disabled={busy || !name}>{unused ? 'Confirm detach' : 'Confirm removal'}</Button>
          <Button type="button" variant="outline" disabled={busy} onClick={() => {setOpen(false); setName('')}}>Cancel</Button>
        </div>
      </form>}
    <p role="status">{busy ? 'Contacting Vault…' : notice}</p>
  </section>
}
