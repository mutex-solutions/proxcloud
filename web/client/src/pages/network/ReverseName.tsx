// The reverse name of a public address: what it is, how far it is, and who has to act next.
import { useId, useRef, useState } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { TriangleAlert } from "lucide-react"
import { toast } from "sonner"
import { Alert, AlertDescription } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ApiError, apiFetch } from "@/lib/api"
import { useProjectInit } from "@/lib/hooks"
import { useManageRegistry } from "@/pages/registry/useRegistry"
import { publicAddressesKey, type PublicAddress, type useReverseNames } from "./reverse-names"
import { TodoItems } from "./TodoItems"

const STATES: Record<string, string> = {
  CHECKING: "Checking the DNS.",
  WAITING_FORWARD: "Add this record first. The portal goes on by itself when it is there.",
  ASKED: "Asked your operator, who asks the provider of this address. This can take days.",
  WRITTEN: "Set. DNS servers may take a few minutes to show it.",
  ACTIVE: "Active",
  REMOVING: "Being removed.",
  FAILED: "The DNS server does not answer. Tried again every minute.",
}

export function ReverseNames({ pid, reverse }: { pid: string; reverse: ReturnType<typeof useReverseNames> }) {
  return (
    <ul className="grid min-w-0 grid-cols-1 gap-4">
      {reverse.addresses.map((a) => (
        <ReverseName key={`${a.serviceId}/${a.ip}`} pid={pid} address={a} reverse={reverse} open={reverse.editing === a.ip}
          setOpen={(open) => reverse.setEditing(open ? a.ip : undefined)} />
      ))}
    </ul>
  )
}

function ReverseName({ pid, address, reverse, open, setOpen }: {
  pid: string; address: PublicAddress; reverse: ReturnType<typeof useReverseNames>; open: boolean; setOpen: (open: boolean) => void
}) {
  const { serviceId, ip } = address
  const r = address.reverse ?? {}
  const name = r.name ?? ""
  const qc = useQueryClient()
  const id = useId()
  const canManage = useManageRegistry(pid) // the same right as for every other cloud resource
  // A suspended project takes no new name, and can still have one removed.
  const init = useProjectInit(pid)
  const canSet = canManage && !!r.offered && init.data?.ok !== false
  const [removing, setRemoving] = useState(false)
  const [typed, setTyped] = useState("")
  const item = useRef<HTMLLIElement>(null)
  const opener = useRef<HTMLButtonElement>(null)
  const change = useMutation({
    mutationFn: async (next?: string) => {
      // The API writes for whatever has the address now, which may be another resource of the project since the page read it.
      if (!(await reverse.fresh()).some((a) => a.serviceId === serviceId && a.ip === ip))
        throw new ApiError(404, 404, `${ip} is no longer on this server or load balancer. Nothing was changed.`)
      return apiFetch<PublicAddress>(
        `/project/${pid}/public-addresses/${encodeURIComponent(serviceId)}/${encodeURIComponent(ip)}/reverse`,
        next === undefined ? { method: "DELETE" } : { method: "PUT", body: { name: next } })
    },
    onSuccess: async (answer) => {
      // A read on its way may still bring the state from before.
      await qc.cancelQueries({ queryKey: publicAddressesKey(pid) })
      qc.setQueriesData<PublicAddress[]>({ queryKey: publicAddressesKey(pid) }, (rows) =>
        rows?.map((a) => (a.serviceId === serviceId && a.ip === ip ? { ...a, ...answer } : a)))
      setOpen(false)
    },
    onError: (e) => {
      if (e instanceof ApiError && e.status === 404) {
        // The address is gone from here, and this dialog with it.
        toast.error(e.message)
        setOpen(false)
        return reverse.refresh()
      }
      // The offer may have ended, or the project been suspended, since the page read them.
      if (!(e instanceof ApiError && e.status === 409)) return
      void qc.invalidateQueries({ queryKey: publicAddressesKey(pid) })
      void qc.invalidateQueries({ queryKey: ["project-init", pid] })
    },
  })
  const ask = (remove: boolean, button: HTMLButtonElement) => {
    opener.current = button
    change.reset()
    setTyped(name)
    setRemoving(remove)
    setOpen(true)
  }
  const error = change.error && <p id={`${id}-error`} role="alert" className="text-sm text-destructive wrap-anywhere">{change.error.message}</p>

  return (
    <li ref={item} className="grid min-w-0 grid-cols-1 gap-2 text-sm" data-testid={`reverse-name-${ip}`}>
      <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-2">
        <div className="min-w-0">
          <p className="text-muted-foreground">Reverse name of <span className="font-mono">{ip}</span></p>
          {name ? <p className="font-mono wrap-anywhere">{name}</p> : <p>No reverse name</p>}
        </div>
        {canSet && (
          <Button variant="outline" size="sm" aria-label={`${name ? "Change" : "Set"} the reverse name of ${ip}`} onClick={(e) => ask(false, e.currentTarget)}>
            {name ? "Change" : "Set"}
          </Button>
        )}
        {canManage && name && (
          <Button variant="outline" size="sm" aria-label={`Remove the reverse name of ${ip}`} onClick={(e) => ask(true, e.currentTarget)}>Remove</Button>
        )}
      </div>
      <div role="status" className="grid min-w-0 grid-cols-1 gap-1 text-muted-foreground empty:hidden">
        {r.state && STATES[r.state] && <p>{STATES[r.state]}</p>}
        {r.message && <p className="wrap-anywhere">{r.message}</p>}
      </div>
      {r.state === "WAITING_FORWARD" && !!r.todo?.length && <TodoItems items={r.todo} />}
      {name && r.kept && <p className="text-muted-foreground">Set by your operator's provider before.</p>}
      {name && r.state === "ACTIVE" && r.forwardOk === false && (
        <p className="text-warning-text wrap-anywhere">{name} does not point at this address any more. Mail servers may refuse your mail.</p>
      )}
      {r.warning ? (
        <Alert>
          <TriangleAlert className="text-warning-text" aria-hidden="true" />
          <AlertDescription className="text-foreground wrap-anywhere">{r.warning}</AlertDescription>
        </Alert>
      ) : r.current && r.current !== name && (
        <p className="text-muted-foreground wrap-anywhere">
          DNS still answers with {r.current} from before. It ends when your operator's provider removes it.
        </p>
      )}

      <Dialog open={open} onOpenChange={(o) => !change.isPending && setOpen(o)} hasDraft={!removing && typed !== name}>
        <DialogContent onCloseAutoFocus={(e) => {
          e.preventDefault()
          // Remove goes with the name.
          const back = opener.current?.isConnected ? opener.current : item.current?.querySelector("button")
          back?.focus()
        }}>
          <form className="grid min-w-0 grid-cols-1 gap-4" onSubmit={(e) => {
            e.preventDefault()
            if (change.isPending) return
            if (removing) change.mutate(undefined)
            else if (canSet && typed.trim()) change.mutate(typed.trim())
          }}>
            <DialogHeader>
              <DialogTitle>{removing ? "Remove reverse name" : "Reverse name"}</DialogTitle>
              <DialogDescription className="wrap-anywhere">
                {removing ? `${ip} no longer answers with ${name}. Mail servers may refuse mail from this address.` : `What DNS answers for ${ip}.`}
              </DialogDescription>
            </DialogHeader>
            {!removing && (
              <div className="grid gap-2">
                <Label htmlFor={`${id}-name`}>Name</Label>
                <Input id={`${id}-name`} value={typed} onChange={(e) => setTyped(e.target.value)} placeholder="mail.example.org" autoComplete="off"
                  autoCapitalize="none" spellCheck={false} className="font-mono" aria-invalid={!!error} aria-describedby={`${id}-hint${error ? ` ${id}-error` : ""}`} />
                <p id={`${id}-hint`} className="text-xs text-muted-foreground">
                  The name your mail server greets with, such as mail.example.org. It needs an A record with this address.{" "}
                  <Link className="underline" to="/docs/guides/servers#reverse-name">Learn more</Link>
                </p>
              </div>
            )}
            {error}
            <DialogFooter>
              <Button type="button" variant="outline" disabled={change.isPending} onClick={() => setOpen(false)}>Cancel</Button>
              {removing
                ? <Button type="submit" variant="destructive" disabled={change.isPending}>{change.isPending ? "Removing…" : "Remove"}</Button>
                : <Button type="submit" disabled={!canSet || !typed.trim() || change.isPending}>{change.isPending ? "Saving…" : "Save"}</Button>}
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </li>
  )
}
