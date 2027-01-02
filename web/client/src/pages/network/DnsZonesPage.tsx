import { useEffect, useMemo, useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import { Globe, ListTree, Plus, RefreshCw, Trash2 } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { EmptyState } from "@/components/empty-state"
import { LoadError } from "@/components/load-error"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  Select, SelectContent, SelectItem, SelectTrigger, SelectValue,
} from "@/components/ui/select"
import { apiFetch } from "@/lib/api"
import { createOnce } from "@/lib/create-key"
import { timeAgo } from "@/lib/format"
import { NO_PROVIDER_HINT, useCloudList, useLocations, useProjectId } from "@/lib/hooks"
import type { CloudResource } from "@/lib/types"
import { useOnChange } from "@/lib/use-on-change"

const zone = (r: CloudResource) => (r.data?.zone as Record<string, any>) ?? {}
// A zone that stays at Cloudflare and is only connected here.
const hosted = (r: CloudResource) => zone(r).backend === "cloudflare"
const HOSTED_STATUS: Record<string, string> = {
  PENDING: "Cloudflare, once the domain uses its name servers",
  NO_ACCESS: "Cloudflare, but the token does not work",
}
const servedBy = (r: CloudResource) => (hosted(r) ? HOSTED_STATUS[zone(r).status as string] ?? "Cloudflare" : "This cloud")
// managed: the values here that the portal wrote or relies on, and for whom. A save and a delete leave them.
type RRSet = {
  name: string; type: string; ttl?: number; records: Array<{ content: string; proxied?: boolean }>
  managed?: Array<{ owner: string; values: string[] }>
}
// What a save or a delete answers: the values that stayed although they were not in the list.
type Edited = { kept?: string[] } | null
const keptText = (of: { name: string; type: string }, r?: { result: Edited }) =>
  r?.result?.kept?.length ? ` ${of.name} ${of.type} keeps the values the portal needs: ${r.result.kept.join(", ")}` : ""
// The owners the API names (docs/api.md, "DNS names"), in words.
const managedFor = (owner: string) =>
  owner === "another project" ? "somebody else on this cloud" : owner.startsWith("cert/") ? "a certificate" : "something in this project"
const Managed = ({ set }: { set?: RRSet | null }) => set?.managed?.map((m, i) => (
  <p key={i} className="text-xs text-muted-foreground">The portal needs this for {managedFor(m.owner)}: {m.values.join(", ")}</p>
))
type Ownership = {
  id: string; serviceId: string; name: string; state: string; recordName: string;
  recordValue?: string; expiresAt: string; verifiedUntil?: string; nextVerifyAt?: string;
}
const TYPES = ["A", "AAAA", "CAA", "CNAME", "MX", "NS", "PTR", "SRV", "TXT"]
const emptyRecord = { name: "", type: "A", ttl: "3600", content: "" }

export default function DnsZonesPage() {
  const pid = useProjectId()
  const qc = useQueryClient()
  const { data, error, isLoading, refetch, isFetching } = useCloudList(pid, "DNS_ZONE")
  const { data: attached, isSuccess } = useLocations(pid)
  const locations = attached ?? []
  // A dns-hosted location makes no zone: it connects one with a token.
  const serving = locations.filter((l) => l.resourceTypes?.includes("DNS_ZONE"))
  const location = serving.find((l) => l.provider !== "dns-hosted")
  const connects = serving.some((l) => l.provider === "dns-hosted")
  const scope = { serviceId: location?.serviceId ?? "", region: location?.region ?? "" }
  const rows = data ?? []
  // Where nothing is, or can be, connected the page says nothing of Cloudflare.
  const cloudflare = connects || rows.some(hosted)

  const [createOpen, setCreateOpen] = useState(false)
  const [name, setName] = useState("")
  const [ownership, setOwnership] = useState<Ownership | null>(null)
  const [proofError, setProofError] = useState("")
  const [clock, setClock] = useState(() => Date.now())
  useEffect(() => {
    if (!createOpen) return
    const timer = window.setInterval(() => setClock(Date.now()), 1000)
    return () => window.clearInterval(timer)
  }, [createOpen])
  // A project/provider switch cannot reuse an in-memory proof or its token.
  useOnChange(() => { setOwnership(null); setProofError(""); setName("") }, [pid, scope.serviceId])
  const expired = !!ownership && clock >= Date.parse(ownership.state === "VERIFIED" ? ownership.verifiedUntil ?? "" : ownership.expiresAt)
  const canVerify = ownership?.state === "PENDING" && !expired && (!ownership.nextVerifyAt || clock >= Date.parse(ownership.nextVerifyAt))
  const canCreate = ownership?.state === "VERIFIED" && !expired
  const proofPath = `/project/${pid}/dns-ownership`
  const challenge = useMutation({
    mutationFn: () => apiFetch<Ownership>(proofPath, { method: "POST", body: { serviceId: scope.serviceId, name: name.trim() } }),
    onSuccess: (proof) => { setOwnership(proof); setProofError(""); setClock(Date.now()) },
    onError: (e: Error) => setProofError(e.message),
  })
  const verify = useMutation({
    mutationFn: () => apiFetch<Ownership>(`${proofPath}/${ownership!.id}/verify`, { method: "POST", body: { serviceId: ownership!.serviceId } }),
    onSuccess: (proof) => { setOwnership((old) => ({ ...proof, recordValue: old?.recordValue })); setProofError(""); setClock(Date.now()) },
    onError: async (e: Error) => {
      setProofError(e.message)
      if (ownership) {
        // Fetch durable backoff even after resolver/not-visible errors; never
        // infer permission from a stale successful mutation result.
        try {
          const proof = await apiFetch<Ownership>(`${proofPath}/${ownership.id}?serviceId=${encodeURIComponent(ownership.serviceId)}`)
          setOwnership((old) => ({ ...proof, recordValue: old?.recordValue }))
        } catch { /* the original actionable verification error remains visible */ }
      }
    },
  })
  const cancelProof = useMutation({
    mutationFn: () => apiFetch(`${proofPath}/${ownership!.id}?serviceId=${encodeURIComponent(ownership!.serviceId)}`, { method: "DELETE" }),
    onSuccess: () => { setOwnership(null); setProofError("") },
    onError: (e: Error) => setProofError(e.message),
  })
  const [open, setOpen] = useState<CloudResource | null>(null)
  const [record, setRecord] = useState(emptyRecord)
  const [deleting, setDeleting] = useState<CloudResource | null>(null)
  const [deletingRecord, setDeletingRecord] = useState<RRSet | null>(null)

  const refresh = () => qc.invalidateQueries({ queryKey: ["cloud", pid, "DNS_ZONE"] }).then(() => refetch())
  const action = <T,>(r: CloudResource, act: string, body?: Record<string, unknown>) =>
    apiFetch<{ result: T }>(`/project/${pid}/cloud/${r.id}/action`, {
      method: "POST",
      body: { action: act, ...(body ? { data: body } : {}) },
    })

  const records = useQuery({
    queryKey: ["dns-records", open?.id],
    queryFn: () => apiFetch<RRSet[]>(`/project/${pid}/cloud/${open!.id}/records`),
    enabled: !!open,
  })
  const create = useMutation({
    mutationFn: () =>
      createOnce<CloudResource>(`/project/${pid}/cloud`, {
        method: "POST",
        cloud: scope,
        body: { type: "DNS_ZONE", data: { name: ownership!.name, ownershipId: ownership!.id } },
      }),
    onSuccess: () => {
      toast.success("Zone created")
      setCreateOpen(false)
      setName("")
      setOwnership(null)
      setProofError("")
      void refresh()
    },
    onError: async (e: Error) => {
      setProofError(`${e.message} No retry reuses a consumed proof. Refresh the zone list; if the zone is absent, start a new challenge.`)
      void refresh()
      if (ownership) {
        try {
          const proof = await apiFetch<Ownership>(`${proofPath}/${ownership.id}?serviceId=${encodeURIComponent(ownership.serviceId)}`)
          setOwnership((old) => ({ ...proof, recordValue: old?.recordValue }))
        } catch { /* leave the original create failure visible */ }
      }
    },
  })
  const save = useMutation({
    mutationFn: (draft: typeof emptyRecord) =>
      action<Edited>(open!, "SET_RECORD", {
        name: draft.name.trim(),
        type: draft.type,
        ttl: Number(draft.ttl),
        records: draft.content.split("\n").map((l) => l.trim()).filter(Boolean),
      }),
    onSuccess: (r, draft) => {
      toast.success(`Record saved.${keptText(draft, r)}`)
      setRecord((now) => (now === draft ? emptyRecord : now)) // a late answer must not take what was typed since
      void records.refetch()
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const removeRecord = useMutation({
    mutationFn: (r: RRSet) => action<Edited>(open!, "DELETE_RECORD", { name: r.name, type: r.type }),
    onSuccess: (r, set) => {
      toast.success(`Records deleted.${keptText(set, r)}`)
      setDeletingRecord((now) => (now === set ? null : now))
      void records.refetch()
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const remove = useMutation({
    mutationFn: () => apiFetch(`/project/${pid}/cloud/${deleting!.id}`, { method: "DELETE" }),
    onSuccess: () => {
      toast.success(deleting && hosted(deleting) ? "Zone disconnected" : "Zone deleted")
      setDeleting(null)
      void refresh()
    },
    onError: (e: Error) => toast.error(e.message),
  })

  const columns = useMemo<ColumnDef<CloudResource>[]>(
    () => [
      { id: "name", header: sortableHeader("Zone"), accessorFn: (r) => zone(r).name ?? "" },
      ...(cloudflare ? [{ id: "served", header: "Served by", accessorFn: servedBy }] : []),
      { id: "ns", header: "Name servers", accessorFn: (r) => ((zone(r).nameservers as string[]) ?? []).join(", ") },
      { id: "created", header: "Created", accessorFn: (r) => timeAgo(r.createdAt) },
      {
        id: "actions",
        header: "",
        meta: { width: "w-44" },
        cell: ({ row }) => (
          <div className="flex justify-end gap-1">
            <Button variant="ghost" size="sm" onClick={() => setOpen(row.original)}>
              <ListTree className="size-4" /> Records
            </Button>
            <Button variant="ghost" size="sm" aria-label={hosted(row.original) ? "Disconnect" : "Delete"} onClick={() => setDeleting(row.original)}>
              <Trash2 className="size-4" />
            </Button>
          </div>
        ),
      },
    ],
    [cloudflare],
  )

  const apexNS = (r: RRSet) => r.type === "NS" && open && r.name === zone(open).name

  return (
    <>
      <PageHeader
        eyebrow="Networking"
        title="DNS"
        description={
          "Zones served by this cloud's name servers. Delegate your domain to them at your registrar." +
          (connects ? " A domain you have at Cloudflare can stay there and be connected with the API: the guide DNS zones says how." : "")
        }
        actions={
          <>
            <Button variant="outline" size="sm" onClick={() => void refetch()} disabled={isFetching}>
              <RefreshCw className="size-4" /> Refresh
            </Button>
            <Button size="sm" onClick={() => setCreateOpen(true)} disabled={!location}>
              <Plus className="size-4" /> Create zone
            </Button>
          </>
        }
      />
      {error && !data ? (
        <LoadError subject="DNS zones" error={error} retry={refetch} />
      ) : rows.length === 0 && !isLoading ? (
        <EmptyState icon={Globe} title="No DNS zones" hint={isSuccess && !serving.length ? NO_PROVIDER_HINT : connects && !location ? "A domain you have at Cloudflare can be connected with the API. The guide DNS zones says how." : "Create a zone for a domain you own."} />
      ) : (
        <DataTable columns={columns} data={rows} isLoading={isLoading} />
      )}

      <Dialog open={createOpen} onOpenChange={setCreateOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Create zone</DialogTitle>
            <DialogDescription>Prove control at your current DNS host before any zone is created here. Do not move your name servers yet. A challenge reserves no domain.</DialogDescription>
          </DialogHeader>
          <div className="grid gap-1">
            <Label htmlFor="dns-zone">Domain</Label>
            <Input id="dns-zone" value={name} disabled={!!ownership || challenge.isPending} onChange={(e) => setName(e.target.value)} placeholder="example.org" />
          </div>
          {ownership ? (
            <div className="grid gap-3 text-sm">
              <p><strong>1. Publish this TXT record</strong> at your current DNS provider. Use TTL 60 if offered; do not use a CNAME. Some providers append the domain automatically.</p>
              <div className="grid gap-1">
                <Label htmlFor="dns-proof-name">Full record name</Label>
                <Input id="dns-proof-name" readOnly value={ownership.recordName} className="font-mono text-xs" />
                <Label htmlFor="dns-proof-value">Exact TXT value (shown only for this challenge)</Label>
                <textarea id="dns-proof-value" readOnly value={ownership.recordValue ?? "Token is no longer available. Start a new challenge."} className="min-h-20 w-full break-all border bg-transparent p-2 font-mono text-xs" />
              </div>
              <p><strong>2. Verify</strong> after publishing. DNS caches, including negative caches, may delay visibility. The challenge expires at {new Date(ownership.expiresAt).toLocaleString()}.</p>
              <p role="status">Status: <strong>{expired ? "EXPIRED" : ownership.state}</strong>{ownership.verifiedUntil && ` · Create before ${new Date(ownership.verifiedUntil).toLocaleString()}`}</p>
              {canCreate ? <p><strong>3. Create the zone</strong> now. This proof works once, for this exact project, provider and domain. Afterwards copy your records, then delegate to the name servers in the list.</p> : null}
              <div className="flex flex-wrap gap-2">
                <Button variant="outline" disabled={!canVerify || verify.isPending || cancelProof.isPending} onClick={() => verify.mutate()}>{verify.isPending ? "Checking DNS…" : "Verify TXT record"}</Button>
                <Button variant="ghost" disabled={verify.isPending || create.isPending || cancelProof.isPending} onClick={() => cancelProof.mutate()}>Cancel challenge / start over</Button>
              </div>
            </div>
          ) : null}
          {proofError ? <p role="alert" className="text-sm text-destructive">{proofError}</p> : null}
          <DialogFooter>
            <Button variant="outline" disabled={create.isPending || verify.isPending} onClick={() => setCreateOpen(false)}>Close</Button>
            {ownership ? <Button disabled={create.isPending || !canCreate || verify.isPending || cancelProof.isPending} onClick={() => create.mutate()}>{create.isPending ? "Creating…" : "Create verified zone"}</Button>
              : <Button disabled={challenge.isPending || !name.trim() || !location} onClick={() => challenge.mutate()}>{challenge.isPending ? "Starting…" : "Get ownership TXT record"}</Button>}
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog
        open={!!open}
        onOpenChange={(o) => {
          if (!o) {
            setOpen(null)
            setRecord(emptyRecord) // a draft for this zone must not be saved into the next one
          }
        }}
      >
        <DialogContent className="sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>{open ? zone(open).name : ""}</DialogTitle>
            <DialogDescription>Saving a name and type replaces all its records, but for the values the portal needs.</DialogDescription>
          </DialogHeader>
          {records.isError ? (
            <p className="text-sm text-destructive">{(records.error as Error).message}</p>
          ) : (
            <table className="w-full text-sm">
              <thead>
                <tr className="text-left text-muted-foreground">
                  <th className="py-1">Name</th><th>Type</th><th>TTL</th><th>Content</th><th />
                </tr>
              </thead>
              <tbody>
                {(records.data ?? []).map((r) => (
                  <tr key={r.name + r.type} className="border-t align-top">
                    <td className="py-1 break-all">{r.name}</td>
                    <td>{r.type}</td>
                    <td>{open && hosted(open) && r.ttl === 1 ? "Auto" : r.ttl}</td>
                    <td className="break-all">{r.records.map((x) => (x.proxied ? `${x.content} (proxied)` : x.content)).join(", ")}<Managed set={r} /></td>
                    <td className="text-right">
                      {apexNS(r) ? null : (
                        <Button variant="ghost" size="sm" aria-label={`Delete ${r.name} ${r.type}`} onClick={() => setDeletingRecord(r)}>
                          <Trash2 className="size-4" />
                        </Button>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
          <div className="grid grid-cols-[1fr_6rem_6rem] gap-2">
            <div className="grid gap-1">
              <Label htmlFor="dns-name">Name</Label>
              <Input id="dns-name" value={record.name} onChange={(e) => setRecord({ ...record, name: e.target.value })} placeholder="www, or @ for the zone" />
            </div>
            <div className="grid gap-1">
              <Label>Type</Label>
              <Select value={record.type} onValueChange={(v) => setRecord({ ...record, type: v })}>
                <SelectTrigger aria-label="Record type"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {TYPES.map((t) => <SelectItem key={t} value={t}>{t}</SelectItem>)}
                </SelectContent>
              </Select>
            </div>
            <div className="grid gap-1">
              <Label htmlFor="dns-ttl">TTL</Label>
              <Input id="dns-ttl" type="number" min={60} value={record.ttl} onChange={(e) => setRecord({ ...record, ttl: e.target.value })} />
            </div>
          </div>
          <div className="grid gap-1">
            <Label htmlFor="dns-content">Content, one record per line</Label>
            <textarea
              id="dns-content"
              className="min-h-16 border bg-transparent p-2 text-sm"
              value={record.content}
              onChange={(e) => setRecord({ ...record, content: e.target.value })}
            />
          </div>
          <DialogFooter>
            <Button disabled={save.isPending || !record.content.trim()} onClick={() => save.mutate(record)}>Save record</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!deletingRecord} onOpenChange={(o) => !o && setDeletingRecord(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete {deletingRecord?.type} records of {deletingRecord?.name}?</DialogTitle>
            <DialogDescription>
              All of them go, but for the values the portal needs, and this cannot be undone: {deletingRecord?.records.map((x) => x.content).join(", ")}
            </DialogDescription>
          </DialogHeader>
          <Managed set={deletingRecord} />
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeletingRecord(null)}>Cancel</Button>
            <Button variant="destructive" disabled={removeRecord.isPending} onClick={() => removeRecord.mutate(deletingRecord!)}>Delete records</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!deleting} onOpenChange={(o) => !o && setDeleting(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{deleting && hosted(deleting) ? "Disconnect" : "Delete"} {deleting ? zone(deleting).name : ""}?</DialogTitle>
            <DialogDescription>
              {deleting && hosted(deleting)
                ? "The domain and your own records stay at Cloudflare. Records the portal wrote there for this project are removed, so what uses them stops working under these names. If the token does not work any more, they stay and you remove them at Cloudflare."
                : "Every record in the zone is deleted and the domain stops resolving."}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleting(null)}>Cancel</Button>
            <Button variant="destructive" disabled={remove.isPending} onClick={() => remove.mutate()}>{deleting && hosted(deleting) ? "Disconnect zone" : "Delete zone"}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
