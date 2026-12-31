import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { apiFetch, type ReqOpts } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"
import { useAdminGet } from "@/lib/hooks"

type Release = { releaseId: string; name: string; licenceRevision: string; licenceUrl: string }
type CatalogISO = {
  id: string; name: string; state: string; releaseId?: string; sha256?: string; licenceRevision?: string
  provenanceApproved: boolean; acknowledgedAt?: string; customerVisible: boolean; inUse: boolean; removalEligible: boolean
}

const catalogState = (iso: CatalogISO) => {
  switch (iso.state) {
    case "uploading": return "Downloading"
    case "checking": return "Checking"
    case "deleting": return "Removing"
    case "failed": return "Import failed"
    case "ready": return iso.customerVisible ? "Ready · Visible to customers" : "Ready · Hidden from customers"
    default: return iso.state
  }
}

export function ProviderISOCatalog({ id }: { id: string }) {
  const path = `/admin/service/${id}/media-catalog`
  const qc = useQueryClient()
  const { data: me } = useAdminMe()
  const canManage = hasPermission(me?.permissions ?? [], "admin:service:manage")
  const releases = useAdminGet<Release[]>(`${path}/releases`)
  const [releaseID, setReleaseID] = useState("")
  const update = useMutation({
    mutationFn: ({ target = path, ...options }: ReqOpts & { target?: string }) => apiFetch(target, options),
    onSettled: () => qc.invalidateQueries({ queryKey: ["admin-get", path] }),
  })
  const importing = update.isPending && update.variables?.method === "POST"
  const rows = useQuery({
    queryKey: ["admin-get", path],
    queryFn: () => apiFetch<CatalogISO[]>(path),
    staleTime: 0,
    refetchInterval: (q) => importing || q.state.data?.some((iso) => ["uploading", "checking", "deleting"].includes(iso.state)) ? 5000 : false,
  })
  const available = (releases.data ?? []).filter((release) => !rows.data?.some((iso) => iso.releaseId === release.releaseId &&
    // Legacy catalog rows have no import journal and do not reserve the release.
    (iso.removalEligible || iso.state === "uploading" || iso.state === "checking" || iso.state === "deleting" || iso.provenanceApproved)))
  const selected = available.find((release) => release.releaseId === releaseID)

  return (
    <Card>
      <CardHeader>
        <CardTitle>Official ISO catalog</CardTitle>
      </CardHeader>
      <CardContent className="grid gap-4 text-sm">
        <p className="text-muted-foreground">Import a reviewed installer from its publisher to this provider. Ready installers stay hidden until you acknowledge the licence for that file.</p>
        {releases.error && <p role="alert">Could not list reviewed releases: {releases.error.message}</p>}
        {rows.error && <p role="alert">Could not list catalog imports: {rows.error.message}</p>}
        {update.error && <p role="alert" className="text-destructive">{update.error.message}</p>}
        {releases.isLoading || rows.isLoading ? <p role="status">Loading ISO catalog…</p> : null}
        {importing && <p role="status">Downloading and checking the official ISO…</p>}
        {canManage && !rows.error && !releases.error && available.length > 0 && (
          <div className="flex flex-wrap items-end gap-3">
            <div className="grid min-w-0 gap-2">
              <Label htmlFor="iso-catalog-release">Reviewed release</Label>
              <Select value={selected?.releaseId ?? ""} onValueChange={setReleaseID} disabled={update.isPending || rows.isLoading}>
                <SelectTrigger id="iso-catalog-release" className="w-full"><SelectValue placeholder="Choose a release" /></SelectTrigger>
                <SelectContent>
                  {available.map((release) => <SelectItem key={release.releaseId} value={release.releaseId}>{release.name}</SelectItem>)}
                </SelectContent>
              </Select>
            </div>
            <Button disabled={!selected || update.isPending || rows.isLoading} onClick={() => selected && update.mutate({ method: "POST", body: { releaseId: selected.releaseId } })}>
              Add the official ISO
            </Button>
          </div>
        )}
        {(releases.data?.length ?? 0) > 0 && (
          <ul aria-label="Reviewed releases" className="grid gap-1 text-muted-foreground">
            {releases.data?.map((release) => (
              <li key={release.releaseId} className="break-words">
                {release.name}{" — "}
                <a href={release.licenceUrl} target="_blank" rel="noreferrer" className="underline underline-offset-4">Licence ({release.licenceRevision})</a>
              </li>
            ))}
          </ul>
        )}
        {rows.isSuccess && rows.data.length === 0 && <p>No ISO imports on this provider.</p>}
        <ul aria-label="Catalog imports" className="divide-y">
          {rows.data?.map((iso) => {
            const target = `${path}/${encodeURIComponent(iso.id)}`
            return (
              <li key={iso.id} className="grid gap-2 py-3">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="min-w-0 break-words font-medium">{iso.name}</span>
                  <Badge variant="outline" role="status">{catalogState(iso)}</Badge>
                  {iso.inUse && <Badge variant="outline">In use</Badge>}
                  {iso.acknowledgedAt && !iso.customerVisible && <span className="text-muted-foreground">Licence acknowledged</span>}
                  {canManage && !rows.error && iso.removalEligible && !iso.inUse && (
                    <Button size="sm" variant="outline" className="ml-auto" disabled={update.isPending} aria-label={`Remove ${iso.name}`} onClick={() => {
                      if (window.confirm(`Remove ${iso.name} from this provider?`)) update.mutate({ method: "DELETE", target })
                    }}>Remove</Button>
                  )}
                </div>
                {canManage && !rows.error && iso.provenanceApproved && iso.state === "ready" && iso.sha256 && !iso.acknowledgedAt && !iso.customerVisible && (
                  <LicenceAcknowledgement key={`${iso.sha256}/${iso.licenceRevision}`} iso={iso} disabled={update.isPending} submit={() => {
                    update.mutate({ method: "PUT", target: `${target}/licence`, body: { acceptedLicence: true } })
                  }} />
                )}
              </li>
            )
          })}
        </ul>
      </CardContent>
    </Card>
  )
}

function LicenceAcknowledgement({ iso, disabled, submit }: { iso: CatalogISO; disabled: boolean; submit: () => void }) {
  const [checked, setChecked] = useState(false)
  const id = `iso-licence-${iso.id}`
  return (
    <div className="grid justify-items-start gap-2">
      <p id={`${id}-artifact`} className="break-all text-muted-foreground">Licence revision {iso.licenceRevision}; file SHA-256: <code>{iso.sha256}</code></p>
      <div className="flex items-start gap-2">
        <Checkbox id={id} checked={checked} onCheckedChange={(value) => setChecked(value === true)} disabled={disabled} aria-describedby={`${id}-artifact`} />
        <Label htmlFor={id}>I have read the licence of this file</Label>
      </div>
      <Button size="sm" variant="outline" disabled={disabled || !checked} onClick={submit}>Acknowledge licence</Button>
    </div>
  )
}
