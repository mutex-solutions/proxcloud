import { useLayoutEffect, useRef, useState } from 'react'
import { Button } from '@/components/ui/button'
import { enableOffered, type Overview, type Target, type VaultClient } from './client'
import { enableAttempt } from './enableAttempt'

export function EnablePanel({info, target, makeClient, onReady, lock, refresh}: {
  info: Overview; target: Target; makeClient: (signal: AbortSignal) => VaultClient; onReady: (ready: Overview) => void;
  lock: (message: string) => void; refresh: () => void
}) {
  const [step, setStep] = useState<'idle' | 'review' | 'sending'>('idle')
  // Keep StrictMode effect setup/cleanup balanced without ever issuing a request at mount.
  const attemptRef = useRef<ReturnType<typeof enableAttempt> | undefined>(undefined)
  const {pid, serviceId, location} = target
  useLayoutEffect(() => {
    const attempt = enableAttempt(info, {pid, serviceId, location}, makeClient)
    attemptRef.current = attempt
    return () => {attempt.cancel(); attemptRef.current = undefined}
  }, [info, makeClient, pid, serviceId, location])
  const offered = enableOffered(info, target)
  const pending = info.state === 'pending'
  const sending = step === 'sending'
  return <section className="max-w-xl space-y-3 rounded-md border p-4" aria-label="Vault setup">
    <h2 className="font-semibold">{pending ? 'Managed Vault setup is pending.' : 'Managed Vault is disabled in this location.'}</h2>
    {offered && (step === 'idle' ? <>
      <p className="text-sm">You can start or continue namespace setup for this project. Checking status does not change the namespace.</p>
      <Button onClick={() => setStep('review')}>{pending ? 'Resume setup…' : 'Enable for project…'}</Button>
    </> : <>
      <p>{pending ? 'Resume Vault setup for this project at the following location?' : 'Enable a Vault namespace for this project at the following location?'}</p>
      <dl className="grid grid-cols-[auto_1fr] gap-x-3 text-sm"><dt>Project</dt><dd>{info.pid}</dd><dt>Location</dt><dd>{info.location}</dd><dt>Vault service</dt><dd>{info.serviceId}</dd></dl>
      <div className="flex gap-2"><Button disabled={sending} onClick={() => {
        if (step !== 'review' || !attemptRef.current) return
        setStep('sending'); void attemptRef.current.submit(onReady, lock)
      }}>{pending ? 'Confirm resume' : 'Confirm enable'}</Button><Button variant="outline" disabled={sending} onClick={() => setStep('idle')}>Cancel</Button></div>
      {sending && <p role="status">Waiting for the project API to confirm setup…</p>}
    </>)}
    {step === 'idle' && <Button variant="outline" onClick={refresh}>Check status</Button>}
  </section>
}
