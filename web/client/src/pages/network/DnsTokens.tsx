// The DNS tokens of a project (backend: internal/cloud/dnsnames): with one the portal writes the records of a domain at
// Cloudflare. No call returns a token, so the page takes one and shows what it can do.
import { useId, useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Plus, RefreshCw, Replace, Trash2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { apiFetch } from "@/lib/api"
import { useProjectId } from "@/lib/hooks"
import { type DnsProvider, type DnsRecord, type DnsToken, type DnsTokenCheck, type TodoItem, dnsTokensKey, nameFor, useDnsTokens } from "./certificates"

const covers = (zone: string, host: string) => host === zone || host.endsWith(`.${zone}`)

// One field and one button. hosts are the names the token is for: writing is proved for each. target gets another token.
export function TokenField({ provider, hosts = [], target, onDone }: { provider: DnsProvider; hosts?: string[]; target?: DnsToken; onDone: () => void }) {
  const pid = useProjectId()
  const qc = useQueryClient()
  const id = useId()
  const [token, setToken] = useState("")
  const tokens = useDnsTokens(pid)
  const field = provider.fields[0]
  const connect = useMutation({
    mutationFn: async () => {
      const path = `/project/${pid}/dns-credentials`
      const saved = target
        ? await apiFetch<DnsToken>(`${path}/${target.id}`, { method: "PUT", body: { token } })
        : await apiFetch<DnsToken>(path, { method: "POST", body: { name: nameFor(hosts[0] ?? provider.id, (tokens.data ?? []).map((t) => t.name)), provider: provider.id, token } })
      // Stored from here on: what a check finds is said, and the token stays.
      const notes: string[] = []
      // Another name of the same certificate may be proved in another way, so only a token that is for none of them is wrong.
      const seen = hosts.filter((h) => saved.zones.some((z) => covers(z.name, h)))
      if (hosts.length && !seen.length) notes.push(`This token does not see the domain of ${hosts.join(", ")}`)
      for (const name of seen) {
        try {
          const { check } = await apiFetch<DnsTokenCheck>(`${path}/${saved.id}/check`, { method: "POST", body: { name } })
          if (check && !check.ok) notes.push(check.message)
        } catch (e) {
          notes.push((e as Error).message)
        }
      }
      if (saved.zones.length > 1) notes.push(`This token can see ${saved.zones.length} domains. A token for one domain alone is safer`)
      return { saved, notes }
    },
    onSuccess: ({ saved, notes }) => {
      toast.success(`DNS token ${saved.name} stored`)
      for (const n of notes) toast.warning(n)
      setToken("")
      void qc.invalidateQueries({ queryKey: dnsTokensKey(pid) })
      onDone()
    },
  })
  if (!field) return null
  return (
    <div className="grid gap-2">
      <Label htmlFor={id}>{provider.name} {field.label}</Label>
      <div className="flex gap-2">
        <Input id={id} type="password" autoComplete="off" value={token} aria-describedby={`${id}-help`} onChange={(e) => setToken(e.target.value)} />
        <Button type="button" variant="outline" disabled={!token.trim() || connect.isPending || tokens.isLoading} onClick={() => connect.mutate()}>
          {connect.isPending ? "Checking…" : target ? "Replace token" : "Connect"}
        </Button>
      </div>
      {connect.error && <p role="alert" className="text-sm text-destructive-text">{connect.error.message}</p>}
      <p id={`${id}-help`} className="text-xs text-muted-foreground">
        {field.help}. The token is stored encrypted and never shown again. From now on everybody who may manage resources in this
        project can change the records of its domains here.
      </p>
    </div>
  )
}

// The token field of a to-do. Where one CNAME record does it as well, the token is the other way and stays folded.
export function TokenWay({ item, provider, hosts, onDone }: { item: TodoItem; provider?: DnsProvider; hosts: string[]; onDone: () => void }) {
  if (!provider || (item.kind !== "dns-credential" && item.kind !== "cname")) return null
  const field = <TokenField provider={provider} hosts={hosts} onDone={onDone} />
  return item.kind === "dns-credential" ? field : (
    <details>
      <summary className="w-fit cursor-pointer text-muted-foreground">The domain is at {provider.name}? A token does it too</summary>
      <div className="mt-2">{field}</div>
    </details>
  )
}

const recordText = (r: DnsRecord) => `${r.name} TXT ${r.value}`
const MAX_ZONES = 10

// used: the site gets certificates itself. Where it does not, the page asks for no token; one that was stored over the API can
// open a domain under DNS, so it can still be looked at, replaced and deleted. undefined: that, or which tokens there are, is
// not known now.
export function DnsTokens({ tokens, providers, used }: { tokens?: DnsToken[]; providers: DnsProvider[]; used?: boolean }) {
  const pid = useProjectId()
  const qc = useQueryClient()
  // null: closed; "new", or the token that gets another value.
  const [edit, setEdit] = useState<DnsToken | "new" | null>(null)
  const [toDelete, setToDelete] = useState<DnsToken | null>(null)
  const invalidate = () => void qc.invalidateQueries({ queryKey: dnsTokensKey(pid) })
  const check = useMutation({
    mutationFn: ({ token, name }: { token: DnsToken; name?: string }) =>
      apiFetch<DnsTokenCheck>(`/project/${pid}/dns-credentials/${token.id}/check`, { method: "POST", body: name ? { name } : {} }),
    onSuccess: (t) => {
      if (t.problem) toast.error(t.problem)
      else if (!t.check) toast.success(`The domains of ${t.name} were read again`)
      else if (t.check.ok) toast.success(t.check.message)
      else toast.error(t.check.message)
    },
    onError: (e: Error) => toast.error(e.message),
    onSettled: invalidate, // also after an error: a value that may have been written is listed
  })
  const del = useMutation({
    mutationFn: (t: DnsToken) => apiFetch<{ leftover?: DnsRecord[] }>(`/project/${pid}/dns-credentials/${t.id}`, { method: "DELETE" }),
    onSuccess: (r) => {
      toast.success("DNS token deleted")
      for (const l of r?.leftover ?? []) toast.warning(`A test record may be left. Delete it at your DNS host: ${recordText(l)}`)
    },
    onError: (e: Error) => toast.error(e.message),
    onSettled: () => { setToDelete(null); invalidate() },
  })
  const providerOf = (t: DnsToken) => providers.find((p) => p.id === t.provider)
  const editProvider = edit === "new" ? providers[0] : edit ? providerOf(edit) : undefined

  const zoneRow = (t: DnsToken, z: DnsToken["zones"][number]) => (
    <li key={z.zoneId} className="flex flex-wrap items-center gap-x-3">
      <span>{z.name}</span>
      <span className={z.editable ? "text-xs text-success-text" : "text-xs text-muted-foreground"}>
        {z.editable ? "Writing was proved" : "Seen"}{!z.active && ", not served there yet"}
      </span>
      {!z.editable && (
        <Button variant="link" size="sm" className="h-auto p-0" disabled={check.isPending} onClick={() => check.mutate({ token: t, name: z.name })} aria-label={`Prove writing for ${z.name} with ${t.name}`}>
          Prove writing
        </Button>
      )}
    </li>
  )

  return (
    <section className="mt-8 grid grid-cols-1 gap-3" aria-labelledby="dns-tokens">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 id="dns-tokens" className="text-base font-medium">DNS tokens</h2>
          <p className="text-sm text-muted-foreground">
            {used ? "With a token the portal proves a domain by itself, at each renewal too. A domain that is only seen may still refuse a change."
              : used === false ? "This site gets no certificates by itself. A token can still open a domain under DNS."
                : "Whether this site uses these tokens is not known right now."}
          </p>
        </div>
        {used && providers.length > 0 && <Button size="sm" variant="outline" onClick={() => setEdit("new")}><Plus className="size-4" /> Add token</Button>}
      </div>
      {tokens?.length === 0 && <p className="text-sm text-muted-foreground">No token is stored.</p>}
      <ul className="grid grid-cols-1 gap-3">
        {tokens?.map((t) => (
          <li key={t.id} aria-label={t.name} className="grid min-w-0 grid-cols-1 gap-2 rounded-lg border p-4 text-sm">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span><span className="font-medium">{t.name}</span> <span className="text-muted-foreground">{providerOf(t)?.name ?? t.provider}</span></span>
              <div className="flex flex-wrap">
                <Button variant="ghost" size="sm" disabled={check.isPending} onClick={() => check.mutate({ token: t })} aria-label={`Read the domains of ${t.name} again`}>
                  <RefreshCw aria-hidden="true" /> Read again
                </Button>
                {providerOf(t) && (
                  <Button variant="ghost" size="sm" onClick={() => setEdit(t)} aria-label={`Replace token ${t.name}`}><Replace aria-hidden="true" /> Replace</Button>
                )}
                <Button variant="ghost" size="sm" onClick={() => setToDelete(t)} aria-label={`Delete token ${t.name}`}><Trash2 aria-hidden="true" /> Delete</Button>
              </div>
            </div>
            {t.problem && <p className="text-destructive-text">{t.problem}</p>}
            <ul className="grid gap-1">
              {t.zones.slice(0, MAX_ZONES).map((z) => zoneRow(t, z))}
              {t.zones.length > MAX_ZONES && (
                <li>
                  <details>
                    <summary className="w-fit cursor-pointer text-xs text-muted-foreground">and {t.zones.length - MAX_ZONES} more</summary>
                    <ul className="mt-1 grid gap-1">{t.zones.slice(MAX_ZONES).map((z) => zoneRow(t, z))}</ul>
                  </details>
                </li>
              )}
            </ul>
            {t.pending?.map((r) => <p key={r.value} className="text-xs text-muted-foreground wrap-anywhere">Being removed: test record {recordText(r)}</p>)}
            {t.leftover?.map((r) => <p key={r.value} className="text-xs text-warning-text wrap-anywhere">Could not be removed. Delete it at your DNS host: {recordText(r)}</p>)}
          </li>
        ))}
      </ul>

      <Dialog open={!!editProvider} onOpenChange={(o) => !o && setEdit(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{edit === "new" ? "Add DNS token" : "Replace DNS token"}</DialogTitle>
            <DialogDescription>
              {edit === "new" ? "The token is checked before it is stored." : "The new token is checked before it takes the place of the old one. What the old one proved has to be proved again."}
            </DialogDescription>
          </DialogHeader>
          {editProvider && <TokenField provider={editProvider} target={edit === "new" || !edit ? undefined : edit} onDone={() => setEdit(null)} />}
        </DialogContent>
      </Dialog>

      <Dialog open={!!toDelete} onOpenChange={(o) => !o && setToDelete(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete DNS token</DialogTitle>
            <DialogDescription>Delete "{toDelete?.name}"? The portal can no longer change the records of its domains. The token itself stays valid until you revoke it at your DNS host.</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setToDelete(null)}>Cancel</Button>
            <Button variant="destructive" disabled={del.isPending} onClick={() => toDelete && del.mutate(toDelete)}>{del.isPending ? "Deleting…" : "Delete"}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </section>
  )
}
