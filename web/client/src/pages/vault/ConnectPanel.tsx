import { useCallback, useEffect, useState } from 'react'
import { Link } from 'react-router-dom'
import { Button } from '@/components/ui/button'
import type { CLIToken } from './client'
import { useOperation, type PanelProps } from './operation'

// Like an application credential: no fetch, storage, clipboard or second display. Leaving the panel drops the only copy.
export function OnceOnlyToken({issued, dismiss}: {issued: CLIToken; dismiss: () => void}) {
  useEffect(() => {
    const timeout = window.setTimeout(dismiss, 30_000)
    return () => window.clearTimeout(timeout)
  }, [dismiss])
  return <section data-private="true" className="space-y-3 rounded-md border p-4" aria-label="One-time CLI token">
    <h3 className="font-semibold">Paste this token at the prompt of <code>bao login</code></h3>
    <p className="break-all"><code>{issued.token}</code></p>
    <p>It {issued.write ? 'can read and write' : 'can only read'} and ends <time dateTime={issued.expiresAt}>{new Date(issued.expiresAt).toLocaleString()}</time>. This display closes after 30 seconds and cannot be opened again.</p>
    <Button onClick={dismiss}>Hide token now</Button>
  </section>
}

export function ConnectPanel(props: PanelProps) {
  const {info} = props
  const {run, busy, notice, setNotice} = useOperation(props)
  const [write, setWrite] = useState(false)
  const [issued, setIssued] = useState<CLIToken>()
  const dismiss = useCallback(() => {setIssued(undefined); setNotice('Token hidden. If you did not save it, get another one.')}, [setNotice])
  const c = info.connection
  if (info.state !== 'ready' || !c) return <p role="status">Connection details require Vault read and project cloud API access.</p>
  return <section className="max-w-3xl space-y-4" aria-label="Connect">
    <h2 className="text-lg font-semibold">Connect</h2>
    <dl className="grid gap-x-4 gap-y-1 text-sm [overflow-wrap:anywhere] sm:grid-cols-[auto_1fr]">
      <dt>Address</dt><dd><code>{c.address}</code></dd><dt>Namespace</dt><dd><code>{c.namespace}</code></dd><dt>Region</dt><dd><code>{c.region}</code></dd>
      <dt>Mounts</dt><dd><code>{c.kvMount}</code> for secrets (KV version 2), <code>{c.transitMount}</code> for Transit keys</dd>
      <dt>Your token</dt><dd>Reads every secret and decrypts with every Transit key of this location.{info.canWrite && ' If you ask for it, it also writes secrets and encrypts.'} It never administers Vault.</dd>
      <dt>A workload</dt><dd>Uses only what its application login grants, nothing else.</dd>
    </dl>
    {c.consoleUrl && <div className="space-y-1">
      <Button asChild variant="outline"><a href={c.consoleUrl} target="_blank" rel="noreferrer noopener">Open in OpenBao</a></Button>
      <p className="text-sm text-muted-foreground">Opens the browser console of OpenBao in a new tab, in this namespace. You sign in there with your own account.</p>
    </div>}
    <pre className="overflow-x-auto rounded-md border bg-muted p-3 text-xs">{`export BAO_ADDR=${c.address}
export BAO_NAMESPACE=${c.namespace}
export BAO_TOKEN_PATH="$XDG_RUNTIME_DIR/bao-token"
bao login > /dev/null
bao kv list -mount=${c.kvMount}`}</pre>
    <p className="text-sm">If your operator has turned on sign-in, run <code>bao login -method=oidc &gt; /dev/null</code> instead of pasting a token{info.canWrite && <>, with <code>role=writer</code> to write</>}. See <Link className="underline" to="/docs/guides/vault#sign-in-from-the-command-line">signing in from the command line</Link>.</p>
    {issued ? <OnceOnlyToken issued={issued} dismiss={dismiss} /> : <fieldset disabled={busy} className="space-y-3">
      {info.canWrite && <label className="flex items-center gap-2 text-sm"><input type="checkbox" checked={write} onChange={e => setWrite(e.target.checked)} />The token may also write</label>}
      <Button onClick={() => void run(client => client.cliToken(info, write), setIssued)}>Get a CLI token</Button>
    </fieldset>}
    <p role="status">{busy ? 'Contacting Vault…' : notice}</p>
    <p className="text-sm text-muted-foreground">The token ends after one hour or with your sign-in, whichever is first. Keep it out of command arguments and environment variables.
      For applications see <Link className="underline" to="/docs/guides/vault#read-a-secret-in-a-pod">a pod</Link> and <Link className="underline" to="/docs/guides/vault#read-a-secret-in-a-linux-service">a Linux service</Link>.</p>
  </section>
}
