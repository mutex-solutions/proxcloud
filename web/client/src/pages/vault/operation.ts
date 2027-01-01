import { useCallback, useLayoutEffect, useRef, useState } from 'react'
import { noNewData, VaultError, type Overview, type VaultClient } from './client'

export type PanelProps = {info: Overview; makeClient: (signal: AbortSignal) => VaultClient; lock: (s: string) => void}

// Each panel owns a single flight. Old reads/reveals cannot populate the next panel after a switch or lock.
export function useOperation({makeClient, lock}: PanelProps) {
  const active = useRef<AbortController | null>(null)
  const [busy, setBusy] = useState(false)
  const [notice, setNotice] = useState('')
  useLayoutEffect(() => () => {active.current?.abort(); active.current = null}, [makeClient])
  // notFound is for a job whose 404 is about names in its form. Any other 404 closes the panel: what it showed is gone.
  const run = useCallback(async <T,>(job: (c: VaultClient) => Promise<T>, done: (result: T) => void, notFound = '') => {
    if (active.current) return
    const controller = new AbortController(); active.current = controller; setBusy(true); setNotice('')
    try {
      const result = await job(makeClient(controller.signal))
      if (!controller.signal.aborted) done(result)
    } catch (e) {
      if (!controller.signal.aborted) {
        const status = e instanceof VaultError ? e.status : 0
        if (e instanceof VaultError && e.full) setNotice(`${noNewData}.`)
        else if (status === 409) lock('Conflict: the Vault state changed. Check status and load the current metadata before trying again. No action was retried.')
        else if (status === 422 || status === 400) setNotice('Check the path, name, version and input limits. The request was not accepted.')
        else if (status === 429) setNotice('Too many requests, or too many open tokens. Wait a moment and try again. Nothing was changed.')
        else if (status === 404 && notFound) setNotice(notFound)
        else lock(status === 403 || status === 401 ? 'Vault access was refused. Check your session and permissions.' :
          'The operation could not be confirmed. Check status and inspect current metadata before repeating a change.')
      }
    } finally { if (active.current === controller) {active.current = null; setBusy(false)} }
  }, [makeClient, lock])
  return {run, busy, notice, setNotice}
}
