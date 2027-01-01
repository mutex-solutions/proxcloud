import { enableOffered, noNewData, VaultError, type Overview, type Target, type VaultClient } from './client'

// One reviewed overview, one explicit attempt. Consume it before awaiting anything (including rapid clicks).
// Cancel only suppresses late results; the server may already have received the request.
export function enableAttempt(info: Overview, target: Target, makeClient: (signal: AbortSignal) => VaultClient) {
  const controller = new AbortController()
  let spent = false
  return {
    cancel: () => controller.abort(),
    submit: async (onReady: (value: Overview) => void, onFailure: (message: string) => void) => {
      if (spent || controller.signal.aborted || !enableOffered(info, target)) return
      spent = true
      try {
        const ready = await makeClient(controller.signal).enable(info)
        if (!controller.signal.aborted) onReady(ready)
      } catch (e) {
        if (controller.signal.aborted) return
        const status = e instanceof VaultError ? e.status : 0
        onFailure(e instanceof VaultError && e.full ? `${noNewData}.` : status === 401 || status === 403 ? 'Vault enable was refused. Check your session and permissions before checking status.' :
          'Vault enable was not confirmed. Check status in this location before taking further action. The console did not retry the request.')
      }
    },
  }
}
