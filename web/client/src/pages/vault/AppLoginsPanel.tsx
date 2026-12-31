import { useCallback, useEffect, useId, useState } from 'react'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { appCreateAllowed, appExpiryWarning, validAppDraft, validOverlap, type AppCredential, type AppDraft, type AppList, type AppLogin, type KubernetesAccount } from './client'
import { RegistryClusterPicker } from '@/pages/registry/UseInCluster'
import { useManageRegistry, useRegistryClusters } from '@/pages/registry/useRegistry'
import { useOperation, type PanelProps } from './operation'

const empty: AppDraft = {name:'', path:'', days:90}

// This view has no fetch, persistence, clipboard or re-display action. Closing it drops the only UI copy.
export function OnceOnlyCredential({credential, dismiss}: {credential: AppCredential; dismiss: () => void}) {
  useEffect(() => {
    const timeout = window.setTimeout(dismiss, 30_000)
    return () => window.clearTimeout(timeout)
  }, [dismiss])
  return <section data-private="true" className="space-y-3 rounded-md border p-4" aria-label="One-time workload credential">
    <h3 className="font-semibold">Save this credential now</h3>
    <p>Store both IDs in the workload’s secret store. This display closes after 30 seconds. The SecretID cannot be retrieved later.</p>
    <dl className="space-y-1 break-all"><dt>Namespace</dt><dd><code>{credential.namespace}</code></dd>
      <dt>RoleID</dt><dd><code>{credential.roleId}</code></dd><dt>SecretID</dt><dd><code>{credential.secretId}</code></dd>
      <dt>Expires</dt><dd>{credential.expiresAt}</dd>
      {credential.previousExpiresAt && <><dt>The old credential stops</dt><dd>{credential.previousExpiresAt}</dd></>}</dl>
    <Button onClick={dismiss}>Hide credential now</Button>
  </section>
}

function KubernetesFields({pid, value, onChange}: {pid: string; value: KubernetesAccount; onChange: (v: KubernetesAccount) => void}) {
  const id = useId()
  const clusters = useRegistryClusters(pid)
  return <>
    <RegistryClusterPicker pid={pid} id={id} value={value.clusterId} onChange={clusterId => onChange({...value,clusterId})} clusters={clusters} />
    {clusters.error && <p role="alert">Could not load clusters: {clusters.error.message}</p>}
    <label className="block">Kubernetes namespace<Input autoCapitalize="none" autoComplete="off" spellCheck={false} maxLength={63} value={value.namespace} onChange={e => onChange({...value,namespace:e.target.value})} /></label>
    <label className="block">Service account<Input autoCapitalize="none" autoComplete="off" spellCheck={false} maxLength={63} value={value.serviceAccount} onChange={e => onChange({...value,serviceAccount:e.target.value})} /></label>
    <p className="text-sm text-muted-foreground">The cluster must be in this Vault location, and the namespace and the account must exist. If one of them is deleted and made again, it needs a new login.</p>
  </>
}

// Vault administration alone does not allow a grant to an account: the server also asks for the right that lists the namespaces.
function SignInWith({pid, kubernetes, onChange}: {pid: string; kubernetes: boolean; onChange: (kubernetes: boolean) => void}) {
  const canManage = useManageRegistry(pid), hint = useId()
  return <>
    <label className="block">The workload signs in with<select className="mt-1 block w-full rounded-md border bg-background p-2" value={kubernetes ? 'kubernetes' : 'approle'}
      aria-describedby={canManage ? undefined : hint} onChange={e => onChange(e.target.value === 'kubernetes')}>
      <option value="approle">RoleID and SecretID</option><option value="kubernetes" disabled={!canManage}>Kubernetes service account</option>
    </select></label>
    {!canManage && <p id={hint} className="text-sm text-muted-foreground">A Kubernetes service account needs the right to manage this project’s cloud resources.</p>}
  </>
}

export function AppLoginsPanel(props: PanelProps) {
  const {info} = props
  const allowed = info.state === 'ready' && info.canAdmin === true
  return allowed ? <ManageLogins {...props} /> : <p role="status">Application logins require Vault administration access.</p>
}

function ManageLogins({info,makeClient,lock}: PanelProps) {
  const closeOnError = useCallback((message: string) => lock(`${message} If a credential was issued but not received, inspect the login list and revoke that login before you issue another credential.`), [lock])
  const {run,busy,notice,setNotice} = useOperation({info,makeClient,lock:closeOnError})
  const [list, setList] = useState<AppList>()
  const [paths, setPaths] = useState<string[]>()
  const [draft, setDraft] = useState<AppDraft>(empty)
  const [review, setReview] = useState(false)
  const [revoke, setRevoke] = useState<AppLogin>()
  const [replace, setReplace] = useState<AppLogin>()
  const [overlap, setOverlap] = useState(24)
  const [credential, setCredential] = useState<AppCredential>()
  const clear = () => {setPaths(undefined); setDraft(empty); setReview(false); setRevoke(undefined); setReplace(undefined); setOverlap(24)}
  const load = () => {clear(); setList(undefined); void run(c => c.apps(info),setList)}
  // Closing the whole panel removes the credential and forces a fresh status/list check before another operation.
  const dismiss = useCallback(() => lock('Credential display closed. To manage the login, check status and list application logins.'), [lock])
  if (credential) return <OnceOnlyCredential credential={credential} dismiss={dismiss} />
  const canCreate = appCreateAllowed(info,list)
  return <section className="max-w-3xl space-y-4" aria-label="Application logins">
    <h2 className="text-lg font-semibold">Application logins</h2>
    <p className="text-sm text-muted-foreground">Give a workload read-only access to one existing secret path. The list shows metadata, never credentials.</p>
    <fieldset disabled={busy} className="space-y-4">
      <Button variant="outline" onClick={load}>{list ? 'Refresh logins' : 'List application logins'}</Button>
      {list && <>
        {!list.logins.length ? <p>No application logins in this location.</p> : <ul className="divide-y rounded-md border px-3">
          {list.logins.map(l => <li key={l.id} className="flex flex-wrap items-center justify-between gap-2 py-3">
            <div><strong>{l.name}</strong> · <code>{l.path}</code><div className="text-sm">{l.state}{l.expiresAt && ` · ${l.replacedBy ? 'Replaced, stops' : 'Expires'} ${l.expiresAt}`} · {l.lastUsedAt ? `Last used ${l.lastUsedAt}` : 'Not used yet'}</div>
              {l.kubernetes && <dl className="grid grid-cols-[auto_1fr] gap-x-3 text-sm break-all">
                <dt>Service account</dt><dd><code>{l.kubernetes.namespace}/{l.kubernetes.serviceAccount}</code> in cluster <code>{l.kubernetes.clusterId}</code></dd>
                <dt>Role</dt><dd><code>{l.kubernetes.role}</code></dd><dt>Audience</dt><dd><code>{l.kubernetes.audience}</code></dd>
                <dt>Vault namespace</dt><dd><code>{l.kubernetes.vaultNamespace}</code></dd></dl>}
              {l.expiryWarningDays && <p role="status" className="text-sm font-semibold">{appExpiryWarning(l)}</p>}
            </div>
            <div className="flex gap-2">
              {l.canReplace && <Button size="sm" variant="outline" onClick={() => {clear(); setReplace(l); setNotice('')}}>Replace {l.name}…</Button>}
              <Button size="sm" variant="outline" onClick={() => {clear(); setRevoke(l); setNotice('')}}>Revoke {l.name}…</Button>
            </div>
          </li>)}
        </ul>}
        {replace ? <div className="space-y-2 rounded-md border p-4"><p>Issue a new RoleID and SecretID for <strong>{replace.name}</strong> with read access to <code>{replace.path}</code> in location <code>{info.location}</code>?</p>
          <label className="block">Keep the old credential for (0–24 hours)<Input type="number" min={0} max={24} step={1} value={Number.isNaN(overlap) ? '' : overlap} onChange={e => setOverlap(e.target.valueAsNumber)} /></label>
          <p>{overlap === 0 ? 'The old credential and its sessions stop now.' : 'The old credential and its sessions stop after this time, or at its own expiry when that is earlier.'} The new credential will be displayed once.</p>
          <div className="flex gap-2"><Button disabled={!validOverlap(overlap)} onClick={() => {const selected = replace, hours = overlap; clear(); setList(undefined); void run(c => c.replaceApp(info,selected,hours),setCredential)}}>Confirm and issue credential</Button>
            <Button variant="outline" onClick={() => setReplace(undefined)}>Cancel</Button></div></div> : revoke ? <div className="space-y-2 rounded-md border p-4"><p>Revoke <strong>{revoke.name}</strong> and its sessions for <code>{revoke.path}</code> in location <code>{info.location}</code>? This stops future access. It cannot recall values already read.</p>
          <div className="flex gap-2"><Button variant="destructive" onClick={() => {const selected = revoke; clear(); setList(undefined); void run(c => c.revokeApp(info,selected), () => setNotice('Login revoked. List application logins to see the current state.'))}}>Confirm revoke</Button>
            <Button variant="outline" onClick={() => setRevoke(undefined)}>Cancel</Button></div></div> : canCreate && <>
          {!paths ? <Button onClick={() => {clear(); void run(c => c.paths(),setPaths)}}>New application login…</Button> : paths.length === 0 ? <p>No existing paths available for a read grant.</p> :
            <div className="space-y-3 rounded-md border p-4"><h3 className="font-semibold">New application login</h3>
              {review ? <><p>Grant <strong>{draft.name}</strong> read access to <code>{draft.path}</code> for {draft.days} days in project <code>{info.pid}</code>, location <code>{info.location}</code> (service <code>{info.serviceId}</code>)?</p>
                {draft.kubernetes ? <p>The service account <code>{draft.kubernetes.namespace}/{draft.kubernetes.serviceAccount}</code> in cluster <code>{draft.kubernetes.clusterId}</code> gets this access. No password is issued. Anyone who can use that account can read the secret.</p>
                  : <p>Have your workload’s secret store ready. The credential will be displayed once.</p>}
                <div className="flex gap-2"><Button onClick={() => {if (!validAppDraft(draft,list,paths)) return
                  clear(); setList(undefined); void run(c => c.createApp(info,list,paths,draft), made => {
                    if ('secretId' in made) setCredential(made); else setNotice('Access granted. List application logins to see the role and the audience.')
                  }, 'Not found. Check the names and load the current list before trying again.')
                }}>{draft.kubernetes ? 'Confirm access' : 'Confirm and issue credential'}</Button><Button variant="outline" onClick={() => setReview(false)}>Back</Button></div></> : <>
                <label className="block">Login name<Input autoComplete="off" spellCheck={false} maxLength={64} value={draft.name} onChange={e => setDraft({...draft,name:e.target.value})} /></label>
                <SignInWith pid={info.pid} kubernetes={!!draft.kubernetes} onChange={k => setDraft({...draft,kubernetes:k ? {clusterId:'',namespace:'',serviceAccount:''} : undefined})} />
                {draft.kubernetes && <KubernetesFields pid={info.pid} value={draft.kubernetes} onChange={kubernetes => setDraft({...draft,kubernetes})} />}
                <label className="block">Exact secret path<select className="mt-1 block w-full rounded-md border bg-background p-2" value={draft.path} onChange={e => setDraft({...draft,path:e.target.value})}>
                  <option value="">Select an existing path</option>{paths.map(p => <option key={p}>{p}</option>)}
                </select></label>
                <label className="block">Expires after (1–365 days)<Input type="number" min={1} max={365} step={1} value={draft.days || ''} onChange={e => setDraft({...draft,days:Number(e.target.value)})} /></label>
                <div className="flex gap-2"><Button disabled={!validAppDraft(draft,list,paths)} onClick={() => setReview(true)}>Review grant</Button>
                  <Button variant="outline" onClick={clear}>Cancel</Button></div></>}
            </div>}
        </>}
      </>}
    </fieldset>
    <p role="status">{busy ? 'Contacting Vault…' : notice}</p>
    <p className="text-sm text-muted-foreground">Refresh the list to check expiry warnings. If your operator has set up a mail server, Vault administrators of the project also get a mail 14 days and 1 day before a login expires.</p>
    <p className="text-sm text-muted-foreground">Lost the creation response? Inspect the login list and revoke the affected login before you issue another credential.</p>
  </section>
}
