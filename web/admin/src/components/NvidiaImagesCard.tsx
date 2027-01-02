// NvidiaImagesCard: "Add NVIDIA driver" (docs/template-updates.md, "Images with the NVIDIA driver"): the portal makes, on the
// site, an image with the driver from a plain Ubuntu image that is published there. It needs no GitHub integration.

import { useEffect, useMemo, useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { apiFetch, errTitle } from "@/lib/api"
import { fmtDateTime, timeAgo } from "@/lib/format"

const PATH = "/admin/template-updates/nvidia"
const LICENCE = "https://www.nvidia.com/en-us/drivers/nvidia-license/"

type Provider = { id: string; name: string; config?: { provider?: string }; status?: string }
export type NvidiaLine = { line: string; os: string; variant: "os" | "kubernetes"; kubernetesVersion?: string; nodes: string[] }
type NvidiaImage = {
  id: string
  line: string
  node: string
  state: "running" | "failed" | "offered" | "not_offered" | "gone"
  step: string
  code?: string
  message?: string
  vmid?: number
  templateName?: string
  driver?: string
  packages?: string[]
  baseName: string
  requestedBy: string
  createdAt: string
  warnings?: string[]
  users: string[]
  usageProblem?: string
}
export type NvidiaView = {
  serviceId: string
  vmUpdatesEnabled: boolean
  networkProblem?: string
  licence?: { by: string; at: string }
  geforce: { on: boolean; cards: string[]; silentNodes: string[] }
  lines: NvidiaLine[]
  images: NvidiaImage[]
}

const STEP: Record<string, string> = {
  queued: "Waiting for its turn", building: "Starting a copy of the plain image", installing: "Installing the driver", cleaning: "Making the template",
  testing: "Testing a machine made from it", published: "Finishing",
}

// lineLabel says a line in words: "ubuntu-2604" is the server image, "ubuntu-2604-k8s-1.37.4" a Kubernetes node image.
function lineLabel(line: string): string {
  const m = /^ubuntu-(\d{2})(\d{2})(?:-k8s-(.+))?$/.exec(line)
  if (!m) return line
  return m[3] ? `Kubernetes ${m[3]} node (Ubuntu ${m[1]}.${m[2]})` : `Ubuntu ${m[1]}.${m[2]} server`
}

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e))

export function NvidiaImagesCard({ canManage }: { canManage: boolean }) {
  const qc = useQueryClient()
  const providers = useQuery({ queryKey: ["tu-providers"], queryFn: () => apiFetch<Provider[]>("/admin/service") })
  const pve = useMemo(() => (providers.data ?? []).filter((p) => p.config?.provider === "proxmox" && p.status !== "DISABLED"), [providers.data])
  const [picked, setPicked] = useState("")
  const serviceId = picked || pve[0]?.id || ""
  const view = useQuery({
    queryKey: ["tu-nvidia", serviceId],
    queryFn: () => apiFetch<NvidiaView>(`${PATH}?serviceId=${encodeURIComponent(serviceId)}`),
    enabled: !!serviceId,
    retry: false,
    refetchInterval: (q) => (q.state.data?.images.some((i) => i.state === "running") ? 10_000 : false),
  })
  const [adding, setAdding] = useState(false)
  const [deletingId, setDeletingId] = useState("")
  const v = view.data
  const deleting = v?.images.find((i) => i.id === deletingId && i.vmid)
  // The provider's GPU tab has the same GeForce switch.
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ["tu-nvidia"] })
    void qc.invalidateQueries({ queryKey: ["admin-get", `/admin/service/${serviceId}`] })
  }
  const blocked = !v ? "" : !v.vmUpdatesEnabled ? "This site does not run template jobs: set PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED=true and restart the API."
    : v.networkProblem ? `${v.networkProblem}. The driver is installed in a machine on that network, so it also needs a way to the internet.`
      : v.lines.length === 0 ? "No plain Ubuntu 26.04 or 24.04 image is published on this provider yet: publish one first." : ""
  if (!providers.isLoading && pve.length === 0) return null

  return (
    <Card className="mt-4" role="region" aria-label="Images with the NVIDIA driver">
      <CardHeader className="flex flex-row flex-wrap items-center justify-between gap-2">
        <CardTitle className="text-base">Images with the NVIDIA driver</CardTitle>
        <div className="flex flex-wrap items-center gap-2">
          {pve.length > 1 && (
            <Select value={serviceId} onValueChange={setPicked}>
              <SelectTrigger aria-label="Proxmox provider of the driver images" className="w-56"><SelectValue /></SelectTrigger>
              <SelectContent>{pve.map((p) => <SelectItem key={p.id} value={p.id}>{p.name}</SelectItem>)}</SelectContent>
            </Select>
          )}
          <Button size="sm" disabled={!canManage || !v || !!blocked} onClick={() => setAdding(true)}>Add NVIDIA driver</Button>
        </div>
      </CardHeader>
      <CardContent className="space-y-3 text-sm">
        <p className="text-xs text-muted-foreground">
          The portal adds the driver to newer versions of the Ubuntu images you select here.
          It follows new Kubernetes versions only after you make a Kubernetes node image with the driver.
        </p>
        {view.error && (
          <Alert variant="destructive"><AlertTitle>The driver images could not be read</AlertTitle><AlertDescription>{errText(view.error)}</AlertDescription></Alert>
        )}
        {blocked && <Alert><AlertTitle>Not possible yet</AlertTitle><AlertDescription>{blocked}</AlertDescription></Alert>}
        {!!v?.images.length && (
          <Table aria-label="Images with the NVIDIA driver">
            <TableHeader>
              <TableRow><TableHead>Image</TableHead><TableHead>Node</TableHead><TableHead>State</TableHead><TableHead /></TableRow>
            </TableHeader>
            <TableBody>
              {v.images.map((i) => (
                <TableRow key={i.id}>
                  <TableCell>
                    <div className="font-medium">{lineLabel(i.line)}</div>
                    {i.templateName && <div className="font-mono text-xs text-muted-foreground">{i.templateName} · VM {i.vmid}</div>}
                    {i.driver && <div className="text-xs text-muted-foreground" title={i.packages?.join("\n")}>Driver {i.driver}</div>}
                    <div className="text-xs text-muted-foreground" title={fmtDateTime(i.createdAt)}>From <span className="font-mono">{i.baseName}</span></div>
                    <div className="text-xs text-muted-foreground">{timeAgo(i.createdAt)} · {i.requestedBy === "system:plain-image" ? "by itself, for a newer plain image" : i.requestedBy}</div>
                  </TableCell>
                  <TableCell className="font-mono text-xs">{i.node}</TableCell>
                  <TableCell className="max-w-sm whitespace-normal break-words text-xs">
                    {i.state === "running" ? <Badge variant="outline">{STEP[i.step] ?? i.step}</Badge>
                      : i.state === "failed" ? <Badge variant="destructive">Failed</Badge>
                        : i.state === "offered" ? <Badge>Offered</Badge>
                          : i.state === "not_offered" ? <Badge variant="secondary">Taken out of the catalog</Badge>
                            : <Badge variant="outline">Deleted</Badge>}
                    {i.state === "failed" && <div className="mt-1">{i.code && <span className="font-mono">{i.code}: </span>}{i.message}</div>}
                    {i.users.length > 0 && <div className="mt-1 text-muted-foreground">In use: {i.users.join("; ")}</div>}
                    {i.usageProblem && <div className="mt-1 text-warning-text">{i.usageProblem}</div>}
                    {i.warnings?.map((w) => <div key={w} className="mt-1 text-warning-text">{w}</div>)}
                  </TableCell>
                  <TableCell className="text-right">
                    {!!i.vmid && (
                      <Button size="sm" variant="outline" disabled={!canManage || !v.vmUpdatesEnabled || !!i.usageProblem || i.users.length > 0}
                        title={i.users.length > 0 ? "Something still makes machines from it" : undefined} onClick={() => setDeletingId(i.id)}>Delete…</Button>
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        {v?.images.some((i) => i.state === "offered") && <NoCardNote />}
      </CardContent>
      {adding && v && <AddDialog view={v} onClose={() => setAdding(false)} onQueued={refresh} />}
      {deleting && <DeleteDialog image={deleting} onClose={() => setDeletingId("")} onDone={() => { setDeletingId(""); refresh() }} />}
    </Card>
  )
}

function NoCardNote() {
  return (
    <p className="text-xs text-muted-foreground">
      The test of an image has no graphics card: it proves that a machine boots with a kernel, a module and libraries that fit. That a card
      works shows the first server: make one with a GPU flavor on <b>Create server</b> in the client portal and run <code>nvidia-smi</code> on it.
    </p>
  )
}

function AddDialog({ view, onClose, onQueued }: { view: NvidiaView; onClose: () => void; onQueued: () => void }) {
  // Only a site with cards set apart for Kubernetes nodes needs a node image, and it stays until somebody deletes it: not picked by itself.
  const [lines, setLines] = useState<string[]>(() => view.lines.filter((l) => l.variant === "os").map((l) => l.line))
  const [accept, setAccept] = useState(false)
  const [turned, setGeForce] = useState<boolean>() // undefined = not touched: the switch is as the site has it, also when somebody turns it meanwhile
  const geforce = turned ?? view.geforce.on
  const hasGeForce = view.geforce.cards.length > 0 || view.geforce.silentNodes.length > 0
  const count = view.lines.filter((l) => lines.includes(l.line)).reduce((n, l) => n + l.nodes.length, 0)
  const add = useMutation({
    mutationFn: () => apiFetch<{ jobs: { id: string; line: string; node: string }[] }>(PATH, {
      method: "POST", body: { serviceId: view.serviceId, lines, ...(view.licence ? {} : { acceptLicence: accept }), ...(hasGeForce && geforce !== view.geforce.on ? { geforce } : {}) },
    }),
    onSettled: onQueued,
  })
  const { reset } = add
  useEffect(() => reset(), [lines, accept, turned, reset])
  const jobs = add.data?.jobs
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="max-w-xl">
        <DialogHeader>
          <DialogTitle>Add NVIDIA driver</DialogTitle>
          <DialogDescription>
            On each node, the portal starts a copy of the plain image on the smoke-test network, installs the driver and the NVIDIA Container
            Toolkit from Ubuntu's and NVIDIA's package archives (and Docker for a server), makes a template of it, tests that and offers it. The
            plain images stay as they are.
          </DialogDescription>
        </DialogHeader>
        {jobs ? (
          <div className="space-y-3 text-sm" role="status">
            <p>{jobs.length === 1 ? "One image is" : `${jobs.length} images are`} being made, one after the other. The table on the page shows how far they are; you can leave it.</p>
            <NoCardNote />
          </div>
        ) : (
          <div className="space-y-4 text-sm">
            <fieldset className="space-y-2">
              <legend className="mb-1 font-medium">Images</legend>
              {view.lines.map((l) => (
                <div key={l.line} className="flex items-start gap-2">
                  <Checkbox id={`nv-${l.line}`} checked={lines.includes(l.line)}
                    onCheckedChange={(on) => setLines((have) => (on === true ? view.lines.map((x) => x.line).filter((x) => x === l.line || have.includes(x)) : have.filter((x) => x !== l.line)))} />
                  <Label htmlFor={`nv-${l.line}`} className="font-normal">{lineLabel(l.line)} <span className="text-muted-foreground">on {l.nodes.join(", ")}</span></Label>
                </div>
              ))}
              {count > 0 && (
                <p className="text-xs text-muted-foreground">
                  {count === 1 ? "One image" : `${count} images, one after the other`}: about five minutes {count === 1 ? "" : "each "}and up to 10 GiB of the plain
                  image's storage{count === 1 ? "" : " each"}. The portal does the same for each newer plain image.
                </p>
              )}
              {view.lines.some((l) => l.variant === "kubernetes") && (
                <p className="text-xs text-muted-foreground">
                  Node groups with a GPU flavor start from the Kubernetes node image: make it for each version you offer once cards are set apart for Kubernetes
                  nodes. It stays until you delete it.
                </p>
              )}
            </fieldset>
            {hasGeForce && (
              <div className="space-y-1">
                <div className="flex items-start gap-2">
                  <Switch id="nv-geforce" checked={geforce} onCheckedChange={setGeForce} aria-describedby="nv-geforce-why" />
                  <Label htmlFor="nv-geforce">Offer the images for GeForce cards too</Label>
                </div>
                <p id="nv-geforce-why" className="text-xs text-muted-foreground">
                  NVIDIA licenses GeForce software for cards you own and not for data centres (clause 2.8). Turn this on if that fits your site. While
                  it is off, a server with such a card cannot be made from the images, and no node group can be made with one or be enlarged.
                  {view.geforce.cards.length > 0 && ` The cards: ${view.geforce.cards.join(", ")}. A card that Proxmox has no name for counts as one.`}
                  {view.geforce.silentNodes.length > 0 && ` Not known which cards these have, because they do not answer: ${view.geforce.silentNodes.join(", ")}.`}
                </p>
              </div>
            )}
            {view.licence ? (
              <p className="text-xs text-muted-foreground">
                <a className="underline" href={LICENCE} target="_blank" rel="noreferrer">NVIDIA's licence</a> applies to you, who run this site. Confirmed by {view.licence.by} on {fmtDateTime(view.licence.at)}.
              </p>
            ) : (
              <div className="flex items-start gap-2">
                <Checkbox id="nv-licence" checked={accept} onCheckedChange={(on) => setAccept(on === true)} />
                <Label htmlFor="nv-licence" className="block font-normal leading-normal">
                  The NVIDIA driver is NVIDIA's software. NVIDIA's licence applies to you, who run this site:{" "}
                  <a className="underline" href={LICENCE} target="_blank" rel="noreferrer">read it</a>.
                </Label>
              </div>
            )}
            {add.error && <Alert variant="destructive"><AlertTitle>{errTitle("Nothing was started", add.error)}</AlertTitle><AlertDescription>{errText(add.error)}</AlertDescription></Alert>}
          </div>
        )}
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>{jobs ? "Close" : "Cancel"}</Button>
          {!jobs && <Button disabled={lines.length === 0 || (!view.licence && !accept) || add.isPending} onClick={() => add.mutate()}>{add.isPending ? "Starting…" : "Add driver"}</Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function DeleteDialog({ image, onClose, onDone }: { image: NvidiaImage; onClose: () => void; onDone: () => void }) {
  const del = useMutation({ mutationFn: () => apiFetch(`${PATH}/${encodeURIComponent(image.id)}`, { method: "DELETE" }), onSuccess: onDone })
  const blocked = image.usageProblem || (image.users.length > 0 && `In use: ${image.users.join("; ")}`)
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Delete {image.templateName}</DialogTitle>
          <DialogDescription>
            This removes template VM {image.vmid} on {image.node} and its disk from Proxmox. It cannot be undone; servers made from it are not touched.{" "}
            {image.line.includes("-k8s-")
              ? "When no Kubernetes node image with the driver is left on any node, of any version, the portal stops adding the driver to newer ones."
              : `When no image of ${lineLabel(image.line)} with the driver is left on any node, the portal stops adding the driver to newer ones.`}
          </DialogDescription>
        </DialogHeader>
        {blocked && <p role="status" className="text-sm text-warning-text">{blocked}</p>}
        {del.error && <Alert variant="destructive"><AlertTitle>Not deleted</AlertTitle><AlertDescription>{errText(del.error)}</AlertDescription></Alert>}
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button variant="destructive" disabled={del.isPending || !!blocked} onClick={() => del.mutate()}>Delete template</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
