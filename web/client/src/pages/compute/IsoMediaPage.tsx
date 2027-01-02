import { useRef, useState, type FormEvent } from "react"
import { useQueryClient } from "@tanstack/react-query"
import { Disc3, Download, RefreshCw, Trash2, Upload } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { EmptyState } from "@/components/empty-state"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { deleteCustomerMedia, importCustomerMedia, isMediaChecksum, isStagingBrowserISO, mediaDeleteAllowed, mediaDeleteError, mediaImportBody,
  mediaImportDisabledReason, mediaImportError, useCustomerMedia, useMediaCapabilities, verifiedMediaCapabilities,
  type CustomerMedia, type MediaCapabilities } from "@/lib/customer-media"
import { fmtBytes, fmtGiB } from "@/lib/format"
import { useLocations, useProjectId, useProjectQuota, useProjectServices } from "@/lib/hooks"
import type { QuotaMetric } from "@/lib/types"
import { browserISOAvailable, browserISOCreateReason, browserISODraft, browserISOError, completeBrowserISO, createBrowserISO, sendBrowserISO } from "@/lib/customer-media-upload"
import { BrowserIsoDialog, type BrowserISOProgress, type BrowserISOSelection } from "./BrowserIsoDialog"

export default function IsoMediaPage() {
  const pid = useProjectId()
  const services = useProjectServices(pid)
  const locations = useLocations(pid, { all: true })
  const [selection, setSelection] = useState({ pid, serviceId: "" })
  // Unlike resource-types, this includes disabled providers: ISO cleanup does not require an open offer.
  const providers = services.isSuccess ? services.data.filter((s) => s.provider === "proxmox") : []
  const active = providers.find((s) => selection.pid === pid && s.id === selection.serviceId) ?? providers[0]
  const region = locations.data?.find((l) => l.serviceId === active?.id)?.region

  return <>
    <PageHeader title="ISO media" eyebrow="Compute" description="Manage project installation ISOs and browse the provider’s read-only catalog." />
    {services.isPending ? <p role="status">Loading providers…</p>
      : services.isError ? <p role="alert">The project’s providers could not be loaded. <Button variant="outline" onClick={() => void services.refetch()}>Retry</Button></p>
      : !active ? <EmptyState icon={Disc3} title="No Proxmox provider" hint="ISO media requires a Proxmox provider attached to this project." />
      : <ProviderMedia key={JSON.stringify([pid, active.id])} pid={pid} serviceId={active.id} region={region}
          providerPicker={(disabled) => <div className="grid gap-2">
            <Label htmlFor="media-provider">Provider</Label>
            <Select value={active.id} onValueChange={(serviceId) => setSelection({ pid, serviceId })} disabled={disabled}>
              <SelectTrigger id="media-provider" className="w-full sm:w-64"><SelectValue /></SelectTrigger>
              <SelectContent>{providers.map((s) => <SelectItem key={s.id} value={s.id}>
                {s.name && s.name !== s.id ? `${s.name} (${s.id})` : s.id}{s.status === "DISABLED" ? " — Disabled" : ""}
              </SelectItem>)}</SelectContent>
            </Select>
          </div>} />}
  </>
}

const statuses: Record<string, { label: string; note?: string }> = {
  uploading: { label: "Staging", note: "The provider is fetching and verifying the ISO." },
  checking: { label: "Checking", note: "The copy outcome is not verified and still holds disk quota. Do not import it again." },
  ready: { label: "Ready" },
  failed: { label: "Failed", note: "No usable ISO was imported. This entry still counts toward the ISO limit until deleted." },
  deleting: { label: "Deleting", note: "Deletion has not been confirmed." },
}

export function MediaTable({ rows, catalog, canManage, onDelete, onResume }: {
  rows: CustomerMedia[]; catalog?: boolean; canManage?: boolean; onDelete?: (row: CustomerMedia) => void; onResume?: (row: CustomerMedia) => void
}) {
  if (!rows.length) return <p className="text-sm text-muted-foreground">{catalog ? "No catalog ISOs are available on this provider." : "No project ISOs on this provider."}</p>
  return <div className="relative overflow-x-auto rounded-md border">
    <table className="w-full text-left text-sm">
      <caption className="sr-only">{catalog ? "Provider catalog" : "Project ISOs"}</caption>
      <thead className="border-b bg-muted text-muted-foreground"><tr>
        <th scope="col" className="px-3 py-2">Name</th>
        <th scope="col" className="px-3 py-2">Status</th>
        <th scope="col" className="px-3 py-2">Size</th>
        <th scope="col" className="px-3 py-2">SHA-256</th>
        {!catalog && canManage && <th scope="col" className="px-3 py-2"><span className="sr-only">Actions</span></th>}
      </tr></thead>
      <tbody className="divide-y">{rows.map((r) => {
        const local = isStagingBrowserISO(r)
        const state = local ? { label: "Staged upload", note: `${fmtBytes(r.offset ?? 0)} of ${fmtBytes(r.sizeBytes)} saved. Only the creator can resume it.` }
          : Object.hasOwn(statuses, r.state) ? statuses[r.state] : { label: "Unknown" }
        return <tr key={r.id}>
          <th scope="row" className="max-w-xs px-3 py-3 align-top font-medium break-words">{r.name}</th>
          <td className="px-3 py-3 align-top"><Badge variant={r.state === "failed" ? "destructive" : "outline"}>{state.label}</Badge>
            {state.note && <p className="mt-1 max-w-sm min-w-40 text-xs text-muted-foreground">{state.note}</p>}
            {!catalog && !!r.usedBy?.length && <p className="mt-1 text-xs text-muted-foreground">Attached to {r.usedBy.length} {r.usedBy.length === 1 ? "server" : "servers"}.</p>}
          </td>
          <td className="px-3 py-3 whitespace-nowrap align-top tabular-nums">{r.sizeBytes > 0 ? fmtBytes(r.sizeBytes) : "—"}</td>
          <td className="max-w-56 min-w-32 px-3 py-3 break-all align-top font-mono text-xs">{isMediaChecksum(r.sha256) ? r.sha256 : "—"}</td>
          {!catalog && canManage && <td className="px-3 py-3 text-right align-top">
            {local && onResume && <Button variant="outline" size="sm" className="mr-2" onClick={() => onResume(r)}>
              {r.offset === r.sizeBytes ? "Finish" : "Resume"}
            </Button>}
            {mediaDeleteAllowed(r) && <Button variant="outline" size="sm" aria-label={`Delete ${r.name}`} onClick={() => onDelete?.(r)}>
              <Trash2 className="size-4" /> Delete
            </Button>}
          </td>}
        </tr>
      })}</tbody>
    </table>
  </div>
}

function MediaLimits({ caps, disk }: { caps?: MediaCapabilities; disk?: QuotaMetric }) {
  return <dl className="grid gap-3 rounded-md border bg-card p-4 text-sm sm:grid-cols-3">
    <div><dt className="text-muted-foreground">Project ISO count</dt><dd className="font-medium">{caps ? `${caps.projectCount} of ${caps.maxPerProject} ISOs` : "Unavailable"}</dd>
      <dd className="text-xs text-muted-foreground">Across all providers; limit for imports here.</dd></div>
    <div><dt className="text-muted-foreground">Project disk quota here</dt><dd className="font-medium">{disk ? `${fmtGiB(disk.used + disk.reserved)} used${disk.limit < 0 ? " · Unlimited" : ` of ${fmtGiB(disk.limit)}`}` : "Unavailable"}</dd>
      <dd className="text-xs text-muted-foreground">Includes ISOs and reservations.</dd></div>
    <div><dt className="text-muted-foreground">Provider URL import limits</dt><dd className="font-medium">{caps ? `${fmtGiB(caps.maxGiB)} per ISO · ${caps.urlMaxHours} h fetch deadline` : "Unavailable"}</dd></div>
  </dl>
}

function ProviderMedia({ pid, serviceId, region, providerPicker }: {
  pid: string; serviceId: string; region?: string; providerPicker: (disabled: boolean) => React.ReactNode
}) {
  const qc = useQueryClient()
  const library = useCustomerMedia(pid, serviceId)
  const capabilities = useMediaCapabilities(pid, serviceId)
  const quota = useProjectQuota(pid, region ? { serviceId, region } : undefined)
  const disk = quota.isSuccess && quota.data.serviceId === serviceId ? quota.data.storage?.gigabytes : undefined
  const caps = capabilities.isSuccess ? verifiedMediaCapabilities(capabilities.data, serviceId) : undefined
  const [importing, setImporting] = useState(false)
  const [compression, setCompression] = useState("raw")
  const [browserISO, setBrowserISO] = useState<BrowserISOSelection>()
  const [progress, setProgress] = useState<BrowserISOProgress>()
  const [toDelete, setToDelete] = useState<CustomerMedia | null>(null)
  const [busy, setBusy] = useState(false)
  const submitting = useRef(false)
  const importButton = useRef<HTMLButtonElement>(null)
  const refreshButton = useRef<HTMLButtonElement>(null)
  const [reviewRequired, setReviewRequired] = useState(false)
  const [notice, setNotice] = useState<{ text: string; error?: boolean }>()
  const rows = library.isSuccess && Array.isArray(library.data) ? library.data : undefined
  const mine = rows?.filter((r) => r.catalog === false) ?? []
  const catalog = rows?.filter((r) => r.catalog === true && r.state === "ready") ?? []
  const disabledReason = capabilities.isPending ? "Checking whether URL imports are available…"
    : mediaImportDisabledReason(caps, disk) ?? (!rows ? "Load the ISO library before importing."
      : mine.some((r) => r.state === "checking") ? "This provider has an ISO copy still being checked. Resolve it before importing again." : undefined)
  const refreshing = library.isFetching || capabilities.isFetching
  const uploadReason = browserISOCreateReason(caps, disk, rows)

  async function refresh(manual = false) {
    const [result] = await Promise.all([
      library.refetch(), capabilities.refetch(),
      qc.invalidateQueries({ queryKey: ["project-quota", pid, serviceId] }),
    ])
    if (manual && result.isSuccess && Array.isArray(result.data)) setReviewRequired(false)
  }

  async function run(task: () => Promise<void>) {
    if (submitting.current) return
    submitting.current = true
    setBusy(true)
    try { await task(); await refresh() } finally { submitting.current = false; setBusy(false) }
  }

  function submitImport(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (disabledReason || reviewRequired || submitting.current) return
    const form = event.currentTarget
    const data = new FormData(form)
    const draft = { name: String(data.get("isoName") ?? ""), url: String(data.get("sourceUrl") ?? ""),
      sha256: String(data.get("sha256") ?? ""), acceptedLicence: data.get("licence") === "on",
      compression: compression === "raw" ? "" : compression, packedSha256: String(data.get("packedSha256") ?? "") }
    const payload = mediaImportBody(draft)
    if (payload.error) { setNotice({ text: payload.error, error: true }); return }
    form.reset() // Drop the masked URL and consent immediately. Neither is put in a query or mutation cache.
    setImporting(false)
    setNotice({ text: "Importing ISO. The request waits for the fetch and copy to finish or enter checking." })
    void run(async () => {
      try {
        const result = await importCustomerMedia(pid, serviceId, draft)
        if (result === "ready") setNotice({ text: "ISO import complete." })
        else if (result === "checking") setNotice({ text: "The copy outcome is still checking. Disk quota is held. Do not resubmit the URL; refresh the library and contact the operator if it remains unresolved." })
        else setNotice({ text: "The copy finished without an ISO. Review the failed entry in the library.", error: true })
      } catch (error) {
        const result = mediaImportError(error)
        setReviewRequired(!!result.uncertain)
        setNotice({ text: result.text, error: true })
      }
    })
  }

  function submitDelete() {
    const row = mine.find((r) => r.id === toDelete?.id)
    if (!row || !mediaDeleteAllowed(row) || caps?.canManage !== true || submitting.current) return
    setToDelete(null)
    setNotice({ text: "Deleting ISO…" })
    void run(async () => {
      try {
        await deleteCustomerMedia(pid, serviceId, row)
        setNotice({ text: "ISO deleted." })
      } catch (error) { setNotice({ text: mediaDeleteError(error), error: true }) }
    })
  }

  function submitBrowserISO(file: File | undefined, draft?: ReturnType<typeof browserISODraft>) {
    if (!browserISO || submitting.current || !browserISOAvailable(caps) || reviewRequired) return
    const selected = browserISO.row
    if (!selected && (!file || !draft || uploadReason)) return
    if (selected && !mine.some((r) => r.id === selected.id && isStagingBrowserISO(r))) return
    setNotice(undefined)
    setProgress({ bytes: selected?.offset ?? 0, size: selected?.sizeBytes ?? file?.size ?? 1 })
    void run(async () => {
      let phase: "create" | "append" | "complete" = selected ? "append" : "create"
      try {
        const row = selected ?? await createBrowserISO(pid, serviceId, draft!)
        if (file) {
          phase = "append"
          await sendBrowserISO(pid, serviceId, row, file, (bytes) => setProgress({ bytes, size: file.size }))
        }
        phase = "complete"
        setProgress({ bytes: row.sizeBytes, size: row.sizeBytes, verifying: true })
        const state = await completeBrowserISO(pid, serviceId, row)
        const text = state === "ready" ? "ISO upload complete." : state === "checking"
          ? "The ISO copy is still checking and holds disk quota. Do not send it again."
          : "The copy finished without an ISO. Review the failed entry in the library."
        setNotice({ text, error: state === "failed" })
      } catch (e) {
        setReviewRequired(phase !== "append")
        setNotice({ text: browserISOError(e, phase), error: true })
      } finally {
        setBrowserISO(undefined)
        setProgress(undefined)
      }
    })
  }

  return <div className="space-y-5">
    <div className="flex flex-wrap items-end justify-between gap-3">
      {providerPicker(busy || importing || !!toDelete || !!browserISO)}
      <div className="flex flex-wrap gap-2">
        <Button ref={refreshButton} variant="outline" disabled={busy || refreshing} onClick={() => void refresh(true)}>
          <RefreshCw className={refreshing ? "size-4 animate-spin" : "size-4"} /> Refresh
        </Button>
        <Button ref={importButton} disabled={busy || !!disabledReason || reviewRequired} onClick={() => { setNotice(undefined); setCompression("raw"); setImporting(true) }}>
          <Download className="size-4" /> Import from URL
        </Button>
        {browserISOAvailable(caps) && <Button disabled={busy || !!uploadReason || reviewRequired} onClick={() => { setNotice(undefined); setBrowserISO({}) }}>
          <Upload className="size-4" /> Upload ISO
        </Button>}
      </div>
    </div>
    {disabledReason && <p className="text-sm text-muted-foreground" role="status">{disabledReason}</p>}
    {browserISOAvailable(caps) && uploadReason && <p className="text-sm text-muted-foreground" role="status">{uploadReason}</p>}
    {notice && !importing && <p className={notice.error ? "text-sm text-destructive-text" : "text-sm"} role={notice.error ? "alert" : "status"}>{notice.text}</p>}
    <MediaLimits caps={caps} disk={disk} />
    {library.isPending ? <p role="status">Loading ISO media…</p>
      : !rows ? <p className="text-sm text-destructive-text" role="alert">Could not load ISO media for this provider. Refresh to try again.</p>
      : <>
        <section className="space-y-2" aria-labelledby="project-isos">
          <h2 id="project-isos" className="text-base font-semibold">Project ISOs</h2>
          <MediaTable rows={mine} canManage={!busy && caps?.canManage === true} onDelete={(row) => { setNotice(undefined); setToDelete(row) }}
            onResume={browserISOAvailable(caps) && !reviewRequired ? (row) => { setNotice(undefined); setBrowserISO({ row }) } : undefined} />
        </section>
        <section className="space-y-2" aria-labelledby="iso-catalog">
          <h2 id="iso-catalog" className="text-base font-semibold">Provider catalog</h2>
          <p className="text-sm text-muted-foreground">Catalog ISOs are read-only and do not count toward project quota.</p>
          <MediaTable rows={catalog} catalog />
        </section>
      </>}
    <Dialog open={importing} onOpenChange={(open) => { setImporting(open); if (!open) setNotice(undefined) }}>
      <DialogContent onCloseAutoFocus={(event) => { event.preventDefault(); (importButton.current?.disabled ? refreshButton : importButton).current?.focus() }}>
        <DialogHeader>
          <DialogTitle>Import ISO from URL</DialogTitle>
          <DialogDescription>Use a direct HTTP or HTTPS URL to an installation ISO. Select the format if the download is compressed.</DialogDescription>
        </DialogHeader>
        <form className="grid gap-4" onSubmit={submitImport} autoComplete="off">
          <div className="grid gap-2"><Label htmlFor="iso-name">Name</Label><Input id="iso-name" name="isoName" required /></div>
          <div className="grid gap-2"><Label htmlFor="iso-url">Source URL (masked)</Label>
            <Input id="iso-url" name="sourceUrl" type="password" autoComplete="new-password" spellCheck={false} required />
          </div>
          <div className="grid gap-2"><Label htmlFor="iso-compression">Download format</Label>
            <Select value={compression} onValueChange={(value) => { if (value) setCompression(value) }}>
              <SelectTrigger id="iso-compression"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="raw">Uncompressed ISO</SelectItem>
                <SelectItem value="gzip">gzip (.iso.gz)</SelectItem>
                <SelectItem value="bzip2">bzip2 (.iso.bz2)</SelectItem>
              </SelectContent>
            </Select>
          </div>
          {compression !== "raw" && <div className="grid gap-2"><Label htmlFor="iso-packed-sha256">Compressed download SHA-256 (optional)</Label>
            <Input id="iso-packed-sha256" name="packedSha256" spellCheck={false} />
            <p className="text-xs text-muted-foreground">Use this field if the publisher lists a checksum for the gzip or bzip2 download.</p>
          </div>}
          <div className="grid gap-2"><Label htmlFor="iso-sha256">Uncompressed ISO SHA-256 (optional)</Label>
            <Input id="iso-sha256" name="sha256" spellCheck={false} />
            <p className="text-xs text-muted-foreground">Use the digest of the uncompressed ISO.</p>
          </div>
          <label className="flex items-start gap-2 text-sm"><input name="licence" type="checkbox" required className="mt-1 accent-primary" />
            I have the right to run this software here.
          </label>
          <p className="text-xs text-muted-foreground">Disk quota is reserved before the download. For a compressed download or an unknown length, the provider reserves its per-ISO limit. A successful import uses the uncompressed size.</p>
          {notice && <p className="text-sm text-destructive-text" role="alert">{notice.text}</p>}
          {disabledReason && <p className="text-sm text-muted-foreground" role="status">{disabledReason}</p>}
          <DialogFooter><Button type="button" variant="outline" onClick={() => { setImporting(false); setNotice(undefined) }}>Cancel</Button>
            <Button type="submit" disabled={!!disabledReason || reviewRequired || busy}>Import ISO</Button></DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
    {browserISO && <BrowserIsoDialog selection={browserISO} maxGiB={caps?.maxGiB ?? 0} busy={busy} progress={progress}
      onClose={() => setBrowserISO(undefined)} onSubmit={submitBrowserISO} restoreFocus={() => refreshButton.current?.focus()} />}
    <Dialog open={!!toDelete} onOpenChange={(open) => { if (!open) setToDelete(null) }}>
      <DialogContent onCloseAutoFocus={(event) => { event.preventDefault(); refreshButton.current?.focus() }}>
        <DialogHeader><DialogTitle>Delete ISO</DialogTitle><DialogDescription>
          Delete “{toDelete?.name}” from this provider? This cannot be undone.
          {toDelete?.state === "checking" && " The provider will delete it only if it can verify the copy has stopped and settle the outcome safely."}
        </DialogDescription></DialogHeader>
        <DialogFooter><Button variant="outline" onClick={() => setToDelete(null)}>Cancel</Button>
          <Button variant="destructive" disabled={busy || caps?.canManage !== true || !mine.some((r) => r.id === toDelete?.id && mediaDeleteAllowed(r))} onClick={submitDelete}>Delete ISO</Button></DialogFooter>
      </DialogContent>
    </Dialog>
  </div>
}
