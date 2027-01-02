// DNS credentials are write-only. Only the provider, domains and checks come back from the API.
import { useId, useRef, useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Plus, RefreshCw, Replace, Trash2 } from "lucide-react"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Textarea } from "@/components/ui/textarea"
import { apiFetch } from "@/lib/api"
import { useProjectId } from "@/lib/hooks"
import { type DnsProvider, type DnsRecord, type DnsToken, type DnsTokenCheck, type TodoItem, dnsTokensKey, nameFor, useDnsTokens } from "./certificates"

const covers = (zone: string, host: string) => host === zone || host.endsWith(`.${zone}`)

const forCertificates = (p: DnsProvider) => !p.levels || p.levels.includes("certificates")
const selectStyle = "h-9 w-full min-w-0 border border-input bg-popover px-3 text-sm"
const writeNote = {
  values: "Each TXT value has its own record.",
  "guarded-set": "If someone changes the same TXT records first, the provider refuses the write.",
  set: "If you edit the same TXT records during a check or renewal, your changes can be lost.",
}

// Read only the fields of this provider. Do not put their values in state or in the mutation cache.
function credentialBody(provider: DnsProvider, form: HTMLFormElement) {
  const data = new FormData(form)
  const fields: Record<string, string> = {}
  for (const f of provider.fields) {
    const raw = String(data.get(f.name) ?? "")
    const value = provider.id === "cloudflare" ? raw.trim() : raw
    if (f.optional && !value.trim()) continue
    if (f.max && new TextEncoder().encode(value).length > f.max) throw new Error(`${f.label} takes at most ${f.max} bytes.`)
    // The API checks patterns in Go's regular expression syntax, not JavaScript's.
    if (!value.trim() || (f.kind === "choice" && !f.choices?.includes(value))) throw new Error(`Check the format of ${f.label}.`)
    fields[f.name] = value
  }
  return !provider.levels && provider.id === "cloudflare" ? { token: fields.token } : { fields }
}

// hosts are the names the token is for: writing is proved for each. A replacement keeps its provider.
function TokenForm({ providers, hosts = [], target, onDone }: { providers: DnsProvider[]; hosts?: string[]; target?: DnsToken; onDone: () => void }) {
  const pid = useProjectId()
  const qc = useQueryClient()
  const id = useId()
  const form = useRef<HTMLFormElement>(null)
  const [choice, setChoice] = useState("")
  const [filled, setFilled] = useState(false)
  const tokens = useDnsTokens(pid)
  const choose = !target && providers.length > 1
  const provider = providers.find((p) => target ? p.id === target.provider : !choose || p.id === choice)
  const connect = useMutation({
    mutationFn: async () => {
      if (!provider || !form.current) throw new Error("Choose a DNS provider.")
      const path = `/project/${pid}/dns-credentials`
      const saved = await apiFetch<DnsToken>(target ? `${path}/${target.id}` : path, {
        method: target ? "PUT" : "POST",
        body: {
          ...(!target && { name: nameFor(hosts[0] ?? provider.id, (tokens.data ?? []).map((t) => t.name)), provider: provider.id }),
          ...credentialBody(provider, form.current),
        },
      })
      form.current?.reset()
      setFilled(false)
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
      if (saved.zones.length > 1) notes.push(`This token can see ${saved.zones.length} domains. Limit it to one if your provider allows it.`)
      return { saved, notes }
    },
    onSuccess: async ({ saved, notes }) => {
      toast.success(`DNS token ${saved.name} stored`)
      for (const n of notes) toast.warning(n)
      await qc.invalidateQueries({ queryKey: dnsTokensKey(pid) }) // the name of the next token comes from this list
      if (form.current) onDone()
    },
  })
  const live = provider?.proof?.match(/^live (\d{4}-\d{2}-\d{2})$/)
  return (
    <div className="grid min-w-0 grid-cols-1 gap-2 text-sm wrap-anywhere">
      {choose && (
        <div className="grid grid-cols-1 gap-1">
          <Label htmlFor={id}>DNS provider</Label>
          <select id={id} className={selectStyle} disabled={connect.isPending} value={choice} onChange={(e) => { setChoice(e.target.value); setFilled(false); connect.reset() }}>
            <option value="" disabled>Choose a provider</option>
            {providers.map((p) => <option key={p.id} value={p.id}>{p.name}</option>)}
          </select>
        </div>
      )}
      {provider && provider.fields.length > 0 && (
        <form key={provider.id} ref={form} method="post" className="grid grid-cols-1 gap-2" autoComplete="off" inert={connect.isPending}
          onChange={(e) => setFilled(e.currentTarget.checkValidity())}
          onSubmit={(e) => { e.preventDefault(); if (!connect.isPending && !tokens.isLoading) connect.mutate() }}>
          {provider.reach && <p className="font-medium">{provider.reach}</p>}
          {(live || provider.proof === "fake") && <Badge variant="outline" className="whitespace-normal">{live ? `Proven live, ${live[1]}` : "Tested against a fake API only"}</Badge>}
          {provider.writes === "set" && <p className="text-xs text-warning-text">{writeNote.set}</p>}
          {provider.fields.map((f, i) => {
            const fieldId = `${id}-${f.name}`
            const props = { id: fieldId, name: f.name, required: !f.optional, autoComplete: "off", "aria-describedby": f.help ? `${fieldId}-help` : undefined }
            return (
              <div key={f.name} className="grid grid-cols-1 gap-2">
                <Label htmlFor={fieldId}>{provider.name} {f.label}{f.optional && " (optional)"}</Label>
                <div className="flex min-w-0 gap-2">
                  {f.kind === "choice" ? (
                    <select {...props} className={selectStyle}>
                      <option value="">{f.optional ? "None" : "Choose"}</option>
                      {f.choices?.map((v) => <option key={v} value={v}>{v}</option>)}
                    </select>
                  ) : f.kind === "text" ? (
                    <Textarea {...props} spellCheck={false} className={f.secret ? "[-webkit-text-security:disc]" : undefined} />
                  ) : <Input {...props} type={f.secret ? "password" : "text"} spellCheck={false} />}
                  {i === provider.fields.length - 1 && (
                    <Button type="submit" variant="outline" disabled={!filled || connect.isPending || tokens.isLoading}>
                      {connect.isPending ? "Checking…" : target ? "Replace token" : "Connect"}
                    </Button>
                  )}
                </div>
                {f.help && <p id={`${fieldId}-help`} className="text-xs text-muted-foreground">{f.help.replace(/\.?$/, ".")}</p>}
              </div>
            )
          })}
          {connect.error && <p role="alert" className="text-sm text-destructive-text">{connect.error.message}</p>}
          <p className="text-xs text-muted-foreground">
            The token is stored encrypted and never shown again.{" "}
            {provider.levels && !provider.levels.includes("records") ? "Certificates only. The portal adds and removes TXT values at challenge names."
              : "Once a zone is connected, everybody who may manage resources in this project can change the records of that zone here."}{" "}
            {provider.guide && <a className="underline" href={`https://github.com/mutex-solutions/proxcloud/blob/main/docs/dns-providers.md${provider.guide}`} target="_blank" rel="noreferrer">{provider.name} guide</a>}
          </p>
        </form>
      )}
    </div>
  )
}

// Where one CNAME record does it as well, the token is the other way and stays folded.
export function TokenWay({ item, providers, hosts, onDone }: { item: TodoItem; providers?: DnsProvider[]; hosts: string[]; onDone: () => void }) {
  const [open, setOpen] = useState(false)
  const offered = providers?.filter(forCertificates)
  if (!offered?.length || (item.kind !== "dns-credential" && item.kind !== "cname")) return null
  const form = <TokenForm providers={offered} hosts={hosts} onDone={onDone} />
  if (item.kind !== "cname" && !item.values?.some((v) => v.value === "CNAME")) return form
  return (
    <details onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary className="w-fit cursor-pointer text-muted-foreground">The domain is at {new Intl.ListFormat("en", { type: "disjunction" }).format(offered.map((p) => p.name))}? A token does it too</summary>
      {open && <div className="mt-2">{form}</div>}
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
  const offered = providers.filter(forCertificates)
  const records = providers.some((p) => !p.levels || p.levels.includes("records"))

  const zoneRow = (t: DnsToken, z: DnsToken["zones"][number]) => (
    <li key={z.zoneId} className="flex flex-wrap items-center gap-x-3 wrap-anywhere">
      <span>{z.name}</span>
      <span className={z.editable ? "text-xs text-success-text" : "text-xs text-muted-foreground"}>
        Seen{z.editable && ` · Writing was proved for ${z.provedFor ?? "a challenge name in this domain"}`}{!z.active && ", not served there yet"}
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
              : used === false ? `This site gets no certificates by itself.${records ? " A token can still open a domain under DNS." : ""}`
                : "Whether this site uses these tokens is not known right now."}
          </p>
        </div>
        {used && offered.length > 0 && <Button size="sm" variant="outline" onClick={() => setEdit("new")}><Plus className="size-4" /> Add token</Button>}
      </div>
      {tokens?.length === 0 && <p className="text-sm text-muted-foreground">No token is stored.</p>}
      <ul className="grid grid-cols-1 gap-3">
        {tokens?.map((t) => {
          const provider = providers.find((p) => p.id === t.provider)
          const writes = provider?.writes
          return <li key={t.id} aria-label={t.name} className="grid min-w-0 grid-cols-1 gap-2 rounded-lg border p-4 text-sm">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span><span className="font-medium">{t.name}</span> <span className="text-muted-foreground">{provider?.name ?? t.provider}</span></span>
              <div className="flex flex-wrap">
                <Button variant="ghost" size="sm" disabled={check.isPending} onClick={() => check.mutate({ token: t })} aria-label={`Read the domains of ${t.name} again`}>
                  <RefreshCw aria-hidden="true" /> Read again
                </Button>
                {provider && (
                  <Button variant="ghost" size="sm" onClick={() => setEdit(t)} aria-label={`Replace token ${t.name}`}><Replace aria-hidden="true" /> Replace</Button>
                )}
                <Button variant="ghost" size="sm" onClick={() => setToDelete(t)} aria-label={`Delete token ${t.name}`}><Trash2 aria-hidden="true" /> Delete</Button>
              </div>
            </div>
            {(t.levels ?? provider?.levels)?.includes("records") === false && <p className="text-xs text-muted-foreground">Certificates only</p>}
            {writes && <p className={writes === "set" ? "text-xs text-warning-text" : "text-xs text-muted-foreground"}>{writeNote[writes]}</p>}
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
        })}
      </ul>

      <Dialog open={!!edit} onOpenChange={(o) => !o && setEdit(null)}>
        <DialogContent className="max-h-[90vh] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>{edit === "new" ? "Add DNS token" : "Replace DNS token"}</DialogTitle>
            <DialogDescription>
              {edit === "new" && "If offered, add the CNAME record once instead. It needs no token. "}
              {edit === "new" ? "The token is checked before it is stored." : "The new token is checked before it takes the place of the old one. What the old one proved has to be proved again."}
            </DialogDescription>
          </DialogHeader>
          {edit && <TokenForm providers={edit === "new" ? offered : providers} target={edit === "new" ? undefined : edit} onDone={() => setEdit(null)} />}
        </DialogContent>
      </Dialog>

      <Dialog open={!!toDelete} onOpenChange={(o) => !o && setToDelete(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete DNS token</DialogTitle>
            <DialogDescription>Delete "{toDelete?.name}"? The portal can no longer use this token. This does not revoke it at your DNS host.</DialogDescription>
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
