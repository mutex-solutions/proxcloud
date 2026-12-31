import { useEffect, useState } from 'react'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { useOperation, type PanelProps } from './operation'
import { Quarantine } from './ReviewPanel'
import { cipherOK, newKeyName, plaintextOK, segment, validPath, type History, type Key } from './client'

const sensitive = { autoComplete: 'off', spellCheck: false, autoCorrect: 'off', autoCapitalize: 'none', 'data-1p-ignore': true, 'data-lpignore': 'true' } as const
const control = 'mt-1 block w-full rounded-md border bg-background p-2'
function Result({text, label, clear}: {text: string; label: string; clear: (s: string) => void}) {
  useEffect(() => {const t = window.setTimeout(() => clear(''), 30_000); return () => window.clearTimeout(t)}, [text, clear])
  return <div className="space-y-2 rounded-md border p-3"><p>{label} · hidden after 30 seconds</p>
    <pre className="max-h-64 overflow-auto whitespace-pre-wrap break-all" data-private="true">{text}</pre>
    <Button size="sm" variant="outline" onClick={() => clear('')}>Hide result</Button></div>
}
function Note({text}: {text: string}) { return <p className="text-sm" role="status">{text}</p> }

export function SecretPanel(props: PanelProps) {
  const {info} = props
  const {run, busy, notice, setNotice} = useOperation(props)
  const [paths, setPaths] = useState<string[]>([])
  const [held, setHeld] = useState<string[]>([])
  const [loaded, setLoaded] = useState(false)
  const [path, setPath] = useState('')
  const [version, setVersion] = useState(0)
  const [history, setHistory] = useState<History>()
  const [draft, setDraft] = useState('')
  const [newPath, setNewPath] = useState('')
  const [result, setResult] = useState('')
  const [confirmDelete, setConfirmDelete] = useState(false)
  const [confirmation, setConfirmation] = useState<{ action: 'destroy' | 'forget'; text: string }>()
  const expected = confirmation?.action === 'destroy' ? `${path} ${version}` : path
  const selected = history?.versions.find(v => v.version === version)
  const live = selected && !selected.deleted && !selected.destroyed
  const reset = () => { setHistory(undefined); setResult(''); setDraft(''); setConfirmDelete(false); setConfirmation(undefined); setVersion(0); setNotice('') }
  const choosePath = (p: string) => {
    reset(); setPath(p); setNewPath('')
    if (p) void run(c => c.history(p), h => { setHistory(h); setVersion(h.currentVersion) })
  }
  const list = () => { reset(); setPath(''); setNewPath(''); void run(c => c.secrets(), r => {setPaths(r.paths); setHeld(r.quarantined); setLoaded(true)}) }
  const saved = () => props.lock('Change confirmed. Check status for current counts and load the updated history.')
  const action = (a: 'delete' | 'undelete' | 'restore') => {
    if (!history || !selected) return
    setResult(''); setConfirmDelete(false); setConfirmation(undefined)
    void run(c => c.versionAction(a, path, selected.version, history.currentVersion), saved)
  }
  return <section className="max-w-2xl space-y-4" aria-label="Versioned secrets">
    <h2 className="text-lg font-semibold">Versioned secrets</h2><p className="text-sm text-muted-foreground">Paths and field names are metadata. Never put passwords or tokens in them. Listing paths and versions does not reveal values.</p>
    <fieldset disabled={busy} className="space-y-4">
      {info.canRead && <><Button variant="outline" onClick={list}>{loaded ? 'Reload paths' : 'List paths'}</Button>
        {loaded && <label className="block">Secret path<select className={control} value={path} onChange={e => choosePath(e.target.value)}>
          <option value="">{paths.length ? 'Choose a path' : 'No stored paths'}</option>{paths.map(p => <option key={p}>{p}</option>)}
        </select></label>}
        <Quarantine names={held} canAdmin={info.canAdmin} release={name => void run(c => c.release(info, 'path', name), saved)} /></>}
      {history && path && <div className="space-y-3 rounded-md border p-4"><label className="block">Version of {path}<select className={control} value={version} onChange={e => {setVersion(Number(e.target.value)); setResult(''); setConfirmDelete(false); setConfirmation(undefined); setNotice('')}}>
        {history.versions.map(v => <option key={v.version} value={v.version}>{`Version ${v.version}${v.version === history.currentVersion ? ' (current)' : ''}${v.destroyed ? ' — destroyed' : v.deleted ? ' — deleted' : ''}`}</option>)}
      </select></label>
        <div className="flex flex-wrap gap-2">{live && info.canRead && <Button onClick={() => {setResult(''); void run(c => c.reveal(path,version), setResult)}}>Reveal version {version}</Button>}
          {live && info.canRead && info.canWrite && version < history.currentVersion && <Button variant="outline" onClick={() => action('restore')}>Restore as a new version</Button>}
          {selected?.deleted && !selected.destroyed && info.canWrite && <Button variant="outline" onClick={() => action('undelete')}>Undo soft delete</Button>}
          {live && info.canWrite && !confirmDelete && <Button variant="outline" onClick={() => {setResult(''); setConfirmation(undefined); setConfirmDelete(true)}}>Soft delete…</Button>}
          {info.canAdmin && history.itemId && selected && !selected.destroyed && <Button variant="outline" onClick={() => {setResult(''); setConfirmDelete(false); setConfirmation({action: 'destroy', text: ''})}}>Destroy version…</Button>}
          {info.canAdmin && history.itemId && <Button variant="outline" onClick={() => {setResult(''); setConfirmDelete(false); setConfirmation({action: 'forget', text: ''})}}>Forget path…</Button>}
        </div>
        {confirmation && <div className="space-y-2">
          <p>{confirmation.action === 'destroy' ? `Permanently destroy version ${version} of ${path}? Other versions and the paid path are kept.` : `Forget ${path}? All versions are deleted, existing app access ends, and one paid path is freed. Older snapshots may still contain this secret.`}</p>
          <label className="block">Type <code>{expected}</code> to confirm<Input {...sensitive} value={confirmation.text} maxLength={277} onChange={e => setConfirmation({...confirmation, text: e.target.value})} /></label>
          <div className="flex gap-2"><Button variant="destructive" disabled={confirmation.text !== expected} onClick={() => {
            setConfirmation(undefined); setResult('')
            const itemId = history.itemId
            if (!itemId) return
            if (confirmation.action === 'destroy' && selected && !selected.destroyed) void run(c => c.destroy(path, itemId, version, confirmation.text), saved)
            if (confirmation.action === 'forget') void run(c => c.forget(path, itemId, confirmation.text), saved)
          }}>{confirmation.action === 'destroy' ? 'Destroy version' : 'Forget path'}</Button><Button variant="outline" onClick={() => setConfirmation(undefined)}>Cancel</Button></div>
        </div>}
        {confirmDelete && <div className="space-y-2"><p>Soft-delete version {version} of {path}? It will be unreadable until restored with Undo soft delete.</p>
          <div className="flex gap-2"><Button variant="destructive" onClick={() => action('delete')}>Confirm soft delete</Button><Button variant="outline" onClick={() => setConfirmDelete(false)}>Cancel</Button></div></div>}
      </div>}
      {info.canWrite && (!path || history) && <div className="space-y-3 rounded-md border p-4">
        <h3 className="font-medium">{path ? `Write a new version of ${path}` : 'Create a secret'}</h3>
        {!path && <label className="block">New path<Input {...sensitive} value={newPath} maxLength={256} onChange={e => setNewPath(e.target.value)} placeholder="shop/db" /></label>}
        <label className="block">All fields (JSON object of strings)<textarea {...sensitive} className={control} rows={4} maxLength={65536} value={draft} onChange={e => setDraft(e.target.value)} /></label>
        <p className="text-sm text-muted-foreground">{path ? `Replaces the complete field map, only if version ${history!.currentVersion} is still current.` : 'Creates a path only if it does not exist.'} Maximum 64 fields and 32 KiB.</p>
        <Button disabled={!draft || !validPath(path || newPath) || (!path && info.secretCount >= info.secretLimit)} onClick={() => {
          setResult(''); void run(c => c.save(path || newPath, path ? history!.currentVersion : 0, draft), saved)
        }}>{path ? 'Save new version' : 'Create secret'}</Button>
      </div>}
    </fieldset>
    {result && <Result text={result} label={`Fields in version ${version}`} clear={setResult} />}
    <Note text={busy ? 'Contacting Vault…' : notice || (!info.canRead && !info.canWrite ? 'You do not have secret read or write access.' : '')} />
  </section>
}

export function TransitPanel(props: PanelProps) {
  const {info} = props
  const {run, busy, notice, setNotice} = useOperation(props)
  const [keys, setKeys] = useState<Key[]>([])
  const [held, setHeld] = useState<string[]>([])
  const [loaded, setLoaded] = useState(false)
  const [name, setName] = useState('')
  const [newKey, setNewKey] = useState('')
  const [mode, setMode] = useState<'encrypt' | 'decrypt'>(info.canWrite ? 'encrypt' : 'decrypt')
  const [input, setInput] = useState('')
  const [result, setResult] = useState('')
  const [change, setChange] = useState<'' | 'config' | 'delete'>('')
  const [minimum, setMinimum] = useState(1)
  const [confirm, setConfirm] = useState('')
  const selected = keys.find(k => k.name === name)
  const reset = () => {setResult(''); setInput(''); setNotice(''); setChange(''); setConfirm('')}
  const changed = () => props.lock('Key change confirmed. Check status and reload the key list.')
  return <section className="max-w-2xl space-y-4" aria-label="Transit keys"><h2 className="text-lg font-semibold">Transit keys</h2>
    <p className="text-sm text-muted-foreground">Key material stays in Vault. Keep your ciphertext; rotating a key does not re-encrypt it.</p>
    <fieldset disabled={busy} className="space-y-4">
      {info.canAdmin && <div className="space-y-2 rounded-md border p-4"><label className="block">New key name<Input {...sensitive} value={newKey} maxLength={64} onChange={e => setNewKey(e.target.value)} /></label>
        {newKey && !newKeyName(newKey) && <p className="text-sm text-muted-foreground">Use letters, digits, “_”, “-” and “.”. Start and end with a letter, a digit or “_”.</p>}
        <Button disabled={!newKeyName(newKey) || info.keyCount >= info.keyLimit} onClick={() => {reset(); void run(c => c.createKey(newKey), changed)}}>Create non-exportable key</Button></div>}
      {info.canRead ? <><Button variant="outline" onClick={() => {reset(); setName(''); void run(c => c.keyring(), r => {setKeys(r.keys); setHeld(r.quarantined); setLoaded(true)})}}>{loaded ? 'Reload keys' : 'List keys'}</Button>
        {loaded && <label className="block">Existing key<select className={control} value={name} onChange={e => {reset(); setName(e.target.value)}}>
          <option value="">{keys.length ? 'Choose a key' : 'No Transit keys'}</option>{keys.map(k => <option key={k.name}>{k.name}</option>)}
        </select></label>}
        <Quarantine names={held} canAdmin={info.canAdmin} release={key => {reset(); void run(c => c.release(info, 'key', key), changed)}} /></> : info.canWrite && <label className="block">Existing key name<Input {...sensitive} value={name} onChange={e => {reset(); setName(e.target.value)}} maxLength={64} /></label>}
      {selected && <p>Latest version: {selected.latestVersion} · Minimum decryption version: {selected.minDecryptionVersion}</p>}
      {selected && info.canAdmin && <div className="space-y-2">
        {!change && <div className="flex flex-wrap gap-2">
          <Button variant="outline" onClick={() => {reset(); void run(c => c.rotate(selected), changed)}}>Rotate key</Button>
          {selected.latestVersion > 1 && <Button variant="outline" onClick={() => {reset(); setMinimum(selected.minDecryptionVersion); setChange('config')}}>Change minimum version…</Button>}
          <Button variant="outline" onClick={() => {reset(); setChange('delete')}}>Delete key…</Button>
        </div>}
        {change === 'config' && <>
          <label className="block">Oldest version allowed to decrypt with {name}
            <Input type="number" min={1} max={selected.latestVersion} value={minimum || ''} onChange={e => setMinimum(Number(e.target.value))} /></label>
          <p>Raising the minimum makes older ciphertext unreadable. Lowering it allows older versions to decrypt again. No key material is removed.</p>
          <Button disabled={!Number.isInteger(minimum) || minimum < 1 || minimum > selected.latestVersion || minimum === selected.minDecryptionVersion}
            onClick={() => {reset(); void run(c => c.configureKey(info, selected, minimum), changed)}}>Confirm minimum version</Button>
        </>}
        {change === 'delete' && <>
          <p>Deleting <strong>{name}</strong> removes every version. All ciphertext encrypted with this key will be permanently unreadable, even if you reuse the name.</p>
          <label className="block">Type {name} to confirm<Input {...sensitive} maxLength={64} value={confirm} onChange={e => setConfirm(e.target.value)} /></label>
          <Button variant="destructive" disabled={confirm !== name} onClick={() => {reset(); void run(c => c.deleteKey(info, selected, confirm), changed)}}>Confirm key deletion</Button>
        </>}
        {change && <Button variant="outline" className="ml-2" onClick={reset}>Cancel</Button>}
      </div>}
      {!change && segment(name) && (info.canRead || info.canWrite) && <div className="space-y-3 rounded-md border p-4">
        <label className="block">Operation<select className={control} value={mode} onChange={e => {reset(); setMode(e.target.value === 'decrypt' ? 'decrypt' : 'encrypt')}}>
          {info.canWrite && <option value="encrypt">Encrypt</option>}{info.canRead && <option value="decrypt">Decrypt</option>}
        </select></label>
        <label className="block">{mode === 'encrypt' ? 'Plaintext (standard padded base64, up to 32 KiB decoded)' : 'Vault ciphertext'}
          <textarea {...sensitive} className={control} rows={3} maxLength={mode === 'encrypt' ? 43692 : 49152} value={input} onChange={e => {setResult(''); setInput(e.target.value)}} /></label>
        <Button disabled={mode === 'encrypt' ? !plaintextOK(input) : !cipherOK(input)} onClick={() => {setResult(''); void run(c => c.transit(mode,name,input), s => {setInput(''); setResult(s)})}}>{mode === 'encrypt' ? 'Encrypt input' : 'Decrypt ciphertext'}</Button>
      </div>}
    </fieldset>
    {result && <Result text={result} label={mode === 'encrypt' ? 'Ciphertext' : 'Plaintext (base64)'} clear={setResult} />}
    <Note text={busy ? 'Contacting Vault…' : notice || (!info.canRead && !info.canWrite && !info.canAdmin ? 'You do not have Transit key access.' : '')} />
  </section>
}
