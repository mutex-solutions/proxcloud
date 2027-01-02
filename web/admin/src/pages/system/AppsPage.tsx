import { Fragment, useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { PageHeader } from "@/components/layout/PageHeader"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Switch } from "@/components/ui/switch"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { apiFetch } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"
import { OutboundMailRequests } from "./OutboundMailRequests"

type AppOffer = {
  name: string
  title: string
  summary: string
  version: string
  stability: string
  licences: { name: string; licence: string; url: string }[]
  downloads: string[]
  needs: string[]
  roles: { name: string; image: string; size: { vcpu: number; memoryMiB: number; diskGiB: number }; public: boolean; certificate: boolean }[]
  enabled: boolean
  providers: { serviceId: string; name: string; missingImages: string[]; unreachable: boolean }[]
}

const path = "/admin/apps"
const queryKey = ["app-offers"]

export default function AppsPage() {
  const { data: me } = useAdminMe()
  const canManage = hasPermission(me?.permissions ?? [], "admin:service:manage")
  const client = useQueryClient()
  const apps = useQuery({ queryKey, queryFn: () => apiFetch<AppOffer[]>(path) })
  const [open, setOpen] = useState<string>()
  const [turnOff, setTurnOff] = useState<AppOffer | null>(null)
  const save = useMutation({
    mutationFn: ({ name, enabled }: { name: string; enabled: boolean }) =>
      apiFetch<{ enabled: boolean }>(`${path}/${encodeURIComponent(name)}`, { method: "PUT", body: { enabled } }),
    onSuccess: ({ enabled }, { name }) => {
      client.setQueryData<AppOffer[]>(queryKey, (rows) => rows?.map((app) => app.name === name ? { ...app, enabled } : app))
    },
  })

  return (
    <div className="space-y-4">
      <PageHeader title="Apps" description="Choose which apps customers can install on this site." />
      {apps.isLoading && <p role="status">Checking app images…</p>}
      {apps.error && <p role="alert">{apps.error.message} <Button variant="outline" onClick={() => void apps.refetch()}>Try again</Button></p>}
      {save.error && <p role="alert">Could not change the offer. {save.error.message}</p>}
      {apps.data?.length === 0 && <p>No apps in this release.</p>}
      {!!apps.data?.length && (
        <Table aria-label="Apps in this release">
          <TableHeader>
            <TableRow>
              <TableHead scope="col">App</TableHead>
              <TableHead scope="col">Version</TableHead>
              <TableHead scope="col">Offered</TableHead>
              <TableHead scope="col">Requirements</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {apps.data.map((app) => (
              <Fragment key={app.name}>
                <TableRow>
                  <TableCell className="whitespace-normal">
                    <p className="font-medium">{app.title}</p>
                    <p className="text-muted-foreground">{app.summary}</p>
                  </TableCell>
                  <TableCell>{app.version} ({app.stability})</TableCell>
                  <TableCell>
                    <Switch
                      aria-label={`Offer ${app.title}`}
                      checked={app.enabled}
                      disabled={!canManage || save.isPending || apps.isFetching}
                      onCheckedChange={(enabled) => enabled ? save.mutate({ name: app.name, enabled }) : setTurnOff(app)}
                    />
                  </TableCell>
                  <TableCell>
                    <Button variant="ghost" size="sm" aria-expanded={open === app.name} onClick={() => setOpen(open === app.name ? undefined : app.name)}>
                      {open === app.name ? "Hide details" : "Show details"}
                    </Button>
                    {app.providers.some((p) => p.unreachable || p.missingImages.length > 0) && <p className="text-warning-text">Image availability varies by location.</p>}
                  </TableCell>
                </TableRow>
                {open === app.name && (
                  <TableRow>
                    <TableCell colSpan={4} className="space-y-2 py-3 whitespace-normal wrap-anywhere">
                      <div><strong>Licences:</strong> {app.licences.length ? app.licences.map((l) => `${l.name} (${l.licence}, ${l.url})`).join("; ") : "None listed"}</div>
                      <div><strong>Downloads from:</strong> {app.downloads.join(", ") || "None"}</div>
                      {app.needs.length > 0 && <div><strong>Capabilities:</strong> {app.needs.join(", ")}</div>}
                      <div><strong>Required images:</strong>
                        <ul className="list-disc ps-5">
                          {app.roles.map((r) => <li key={r.name}>{r.name}: {r.image} ({r.size.vcpu} vCPU, {r.size.memoryMiB} MiB RAM, {r.size.diskGiB} GiB disk{r.public ? ", public address" : ""}{r.certificate ? ", certificate" : ""})</li>)}
                        </ul>
                      </div>
                      <div><strong>Proxmox providers:</strong>
                        {app.providers.length === 0 ? " None registered" : (
                          <ul className="list-disc ps-5">
                            {app.providers.map((p) => <li key={p.serviceId}>{p.name || p.serviceId}: {p.unreachable ? "Could not check images" : p.missingImages.length ? `Missing images: ${p.missingImages.join(", ")}` : "Required images available"}</li>)}
                          </ul>
                        )}
                      </div>
                    </TableCell>
                  </TableRow>
                )}
              </Fragment>
            ))}
          </TableBody>
        </Table>
      )}
      <OutboundMailRequests />
      <Dialog open={!!turnOff} onOpenChange={(shown) => { if (!shown) setTurnOff(null) }}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Stop offering {turnOff?.title}?</DialogTitle>
            <DialogDescription>Installed apps go on and can be changed and deleted. Nobody can install a new one.</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setTurnOff(null)}>Cancel</Button>
            <Button disabled={!canManage} onClick={() => {
              if (turnOff) save.mutate({ name: turnOff.name, enabled: false })
              setTurnOff(null)
            }}>Stop offering</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
