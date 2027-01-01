// Rented physical servers: the list, and the page of one with its steps, address, power and return. No console, rescue or
// resize: the API has none for them.
import { useMemo, useState } from "react"
import { Link, useNavigate, useParams } from "react-router-dom"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import { CircleAlert, Play, Plus, RefreshCw, RotateCw, ServerCog, Square, Undo2 } from "lucide-react"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { DetailItem, DetailList } from "@/components/detail-list"
import { EmptyState } from "@/components/empty-state"
import { PageHeader } from "@/components/layout/PageHeader"
import { StatusBadge } from "@/components/status-badge"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import {
  Breadcrumb, BreadcrumbItem, BreadcrumbLink, BreadcrumbList, BreadcrumbPage, BreadcrumbSeparator,
} from "@/components/ui/breadcrumb"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ApiError, apiFetch } from "@/lib/api"
import {
  IMAGE_ISO, bareMetalKey, bareMetalPath, bareMetalSteps, gpuText, powerActions, powerText, useBareMetalOffers, useBareMetalServer,
  useBareMetalServers, type BareMetalServer, type PowerAction,
} from "@/lib/baremetal"
import { BareMetalISOPanel } from "./BareMetalISOPanel"
import { fmtDateTime, timeAgo } from "@/lib/format"
import { useProjectId } from "@/lib/hooks"
import { cn } from "@/lib/utils"
import { useManageRegistry } from "@/pages/registry/useRegistry"

export function BareMetalCrumbs({ page }: { page: string }) {
  return (
    <Breadcrumb>
      <BreadcrumbList>
        <BreadcrumbItem>
          <BreadcrumbLink asChild>
            <Link to={`/p/${useProjectId()}/physical-servers`}>Physical servers</Link>
          </BreadcrumbLink>
        </BreadcrumbItem>
        <BreadcrumbSeparator />
        <BreadcrumbItem>
          <BreadcrumbPage>{page}</BreadcrumbPage>
        </BreadcrumbItem>
      </BreadcrumbList>
    </Breadcrumb>
  )
}

export default function BareMetalPage() {
  const pid = useProjectId()
  const navigate = useNavigate()
  const servers = useBareMetalServers(pid, true)
  const offers = useBareMetalOffers(pid)
  const canManage = useManageRegistry(pid) // the same right as for every other cloud resource
  const classes = offers.data?.classes
  const columns = useMemo<ColumnDef<BareMetalServer, any>[]>(() => [
    {
      id: "name",
      accessorKey: "name",
      header: sortableHeader("Name"),
      cell: ({ row, getValue }) => (
        <Link
          className="inline-block py-1 font-medium hover:underline"
          to={`/p/${pid}/physical-servers/${encodeURIComponent(row.original.id)}`}
          onClick={(e) => e.stopPropagation()}
        >
          {getValue()}
        </Link>
      ),
    },
    {
      id: "status",
      accessorKey: "state",
      header: sortableHeader("Status"),
      cell: ({ row: { original: s } }) => (
        <>
          <StatusBadge status={s.state} />
          <p className="text-xs text-muted-foreground">{bareMetalSteps(s).find((step) => step.current)?.label}</p>
        </>
      ),
    },
    { id: "power", accessorFn: powerText, header: "Power" },
    {
      id: "class",
      accessorKey: "class",
      header: "Class",
      // Not in the accessor: the table keeps its values, and the names can arrive after the servers.
      cell: ({ getValue }) => classes?.find((c) => c.id === getValue())?.name ?? getValue(),
    },
    {
      id: "ip",
      accessorFn: (s) => s.ip ?? "—",
      header: "IP address",
      cell: ({ getValue }) => <span className="font-mono text-[0.8125rem]">{getValue()}</span>,
    },
    {
      id: "ordered",
      accessorKey: "createdAt",
      header: sortableHeader("Ordered"),
      cell: ({ getValue }) => <span className="text-sm text-muted-foreground">{timeAgo(getValue())}</span>,
    },
  ], [pid, classes])
  const order = canManage && offers.data && (
    <Button size="sm" asChild>
      <Link to={`/p/${pid}/physical-servers/new`}>
        <Plus className="size-4" /> Order server
      </Link>
    </Button>
  )

  return (
    <>
      <PageHeader
        title="Physical servers"
        eyebrow="Compute"
        description="Whole machines that this project rents."
        actions={
          <>
            <Button variant="outline" size="sm" onClick={() => void servers.refetch()} disabled={servers.isFetching} aria-label="Refresh">
              <RefreshCw className={servers.isFetching ? "size-4 animate-spin" : "size-4"} />
            </Button>
            {order}
          </>
        }
      />
      {offers.isError && !offers.data && <p className="mb-4 text-sm text-muted-foreground">No new orders: {offers.error.message}</p>}
      {servers.data?.length === 0 ? (
        <EmptyState
          icon={ServerCog}
          title="No physical servers yet"
          hint="Order one: it is installed with your image and SSH key, and joins a network of this project."
          action={order}
        />
      ) : (
        <DataTable
          columns={columns}
          data={servers.data}
          isLoading={servers.isLoading}
          error={servers.data ? null : servers.error}
          onRowClick={(s) => navigate(`/p/${pid}/physical-servers/${encodeURIComponent(s.id)}`)}
        />
      )}
    </>
  )
}

const CONFIRM = {
  off: { title: "Switch off server", button: "Switch off", text: "Its system is asked to shut down. If it still runs after a minute, the power is cut. A server that is switched off is still charged." },
  reboot: { title: "Reboot server", button: "Reboot", text: "Its system is asked to shut down. If it still runs after a minute, the power is cut. Then the server is switched on again." },
}

export function BareMetalDetailPage() {
  const pid = useProjectId()
  const { serverId = "" } = useParams()
  const qc = useQueryClient()
  const query = useBareMetalServer(pid, serverId)
  const offers = useBareMetalOffers(pid).data
  const canManage = useManageRegistry(pid)
  const [dialog, setDialog] = useState<"off" | "reboot" | "return">()
  const [typed, setTyped] = useState("")
  const close = () => {
    setDialog(undefined)
    setTyped("")
  }
  const refresh = () => qc.invalidateQueries({ queryKey: bareMetalKey(pid) })
  const power = useMutation({
    mutationFn: (action: PowerAction) => apiFetch(`${bareMetalPath(pid, serverId)}/power`, { body: { action } }),
    onError: (e: Error) => toast.error(e.message),
    onSettled: refresh,
  })
  const giveBack = useMutation({
    mutationFn: (name: string) => apiFetch(`${bareMetalPath(pid, serverId)}?name=${encodeURIComponent(name)}`, { method: "DELETE" }),
    onSuccess: () => {
      toast.success("Return requested")
      close()
    },
    onError: (e: Error) => toast.error(e.message),
    onSettled: refresh,
  })

  const s = query.data
  if (!s) {
    if (query.isPending) return <p role="status" className="py-20 text-center text-muted-foreground">Loading…</p>
    const missing = query.error instanceof ApiError && query.error.status === 404
    return (
      <EmptyState
        icon={ServerCog}
        title={missing ? "Physical server not found" : "The physical server could not be loaded"}
        hint={query.error?.message}
        action={missing
          ? <Button variant="outline" asChild><Link to={`/p/${pid}/physical-servers`}>Physical servers</Link></Button>
          : <Button variant="outline" onClick={() => void query.refetch()}>Retry</Button>}
      />
    )
  }
  const steps = bareMetalSteps(s)
  const at = steps.findIndex((step) => step.current)
  const can = powerActions(s)
  const rentedClass = offers?.classes.find((c) => c.id === s.class)
  const network = offers?.networks.find((n) => n.id === s.networkId)
  const rented = s.state !== "returning" && s.state !== "returned"
  const confirm = dialog && dialog !== "return" ? CONFIRM[dialog] : undefined

  return (
    <>
      <PageHeader
        title={s.name}
        breadcrumb={<BareMetalCrumbs page={s.name} />}
        actions={rented && canManage && (
          <>
            <Button variant="outline" size="sm" disabled={!can.on || power.isPending} onClick={() => power.mutate("on")}>
              <Play className="size-4" /> Switch on
            </Button>
            <Button variant="outline" size="sm" disabled={!can.off || power.isPending} onClick={() => setDialog("off")}>
              <Square className="size-4" /> Switch off
            </Button>
            <Button variant="outline" size="sm" disabled={!can.reboot || power.isPending} onClick={() => setDialog("reboot")}>
              <RotateCw className="size-4" /> Reboot
            </Button>
            <Button variant="destructive" size="sm" onClick={() => setDialog("return")}>
              <Undo2 className="size-4" /> Return server
            </Button>
          </>
        )}
      />
      <div className="mb-5" role="status"><StatusBadge status={s.state} /></div>
      {s.fault && (
        <Alert variant="destructive" className="mb-5">
          <CircleAlert aria-hidden="true" />
          <AlertTitle>This server needs attention</AlertTitle>
          <AlertDescription>{s.fault}</AlertDescription>
        </Alert>
      )}
      {steps.length > 0 && (
        <ol className="mb-5 grid gap-2 border border-border p-4 text-sm" aria-label={s.state === "installing" ? "Installation" : "Return"}>
          {steps.map((step, i) => (
            <li key={step.label} aria-current={step.current ? "step" : undefined} className={cn(!step.current && "text-muted-foreground", step.current && "font-medium")}>
              {i + 1}. {step.label}{i < at ? " (done)" : step.current ? "…" : ""}
            </li>
          ))}
        </ol>
      )}
      {s.state === "installing" && s.image === IMAGE_ISO && canManage && <BareMetalISOPanel pid={pid} server={s} />}
      <DetailList>
        <DetailItem label="IP address" mono copy={s.ip}>{s.ip ?? "—"}</DetailItem>
        <DetailItem label="Gateway" mono>{s.gateway ?? "—"}</DetailItem>
        <DetailItem label="Network">{network?.name ?? s.networkId}{s.cidr ? ` (${s.cidr})` : ""}</DetailItem>
        <DetailItem label="Power">{powerText(s)}</DetailItem>
        <DetailItem label="Class">{rentedClass?.name ?? s.class}</DetailItem>
        {gpuText(rentedClass) && <DetailItem label="GPUs">{gpuText(rentedClass)}</DetailItem>}
        <DetailItem label="Image">{offers?.images.find((i) => i.id === s.image)?.name ?? s.image}</DetailItem>
        {s.keyName && <DetailItem label="Key pair">{s.keyName}</DetailItem>}
        <DetailItem label="Ordered">{fmtDateTime(s.createdAt)}</DetailItem>
        <DetailItem label="Delivered">{s.deliveredAt ? `${fmtDateTime(s.deliveredAt)} (the charge starts here)` : "Not delivered, so not charged"}</DetailItem>
        {s.returnedAt && <DetailItem label="Returned">{fmtDateTime(s.returnedAt)}</DetailItem>}
        <DetailItem label="ID" mono copy={s.id}>{s.id}</DetailItem>
      </DetailList>

      <Dialog open={!!dialog} onOpenChange={(open) => !open && close()}>
        <DialogContent>
          {confirm ? (
            <>
              <DialogHeader>
                <DialogTitle>{confirm.title}</DialogTitle>
                <DialogDescription>{confirm.text}</DialogDescription>
              </DialogHeader>
              <DialogFooter>
                <Button variant="outline" onClick={close}>Cancel</Button>
                <Button
                  onClick={() => {
                    power.mutate(dialog as PowerAction)
                    close()
                  }}
                >
                  {confirm.button}
                </Button>
              </DialogFooter>
            </>
          ) : (
            <form
              className="grid gap-4"
              onSubmit={(e) => {
                e.preventDefault()
                if (typed === s.name && !giveBack.isPending) giveBack.mutate(typed)
              }}
            >
              <DialogHeader>
                <DialogTitle>Return server</DialogTitle>
                <DialogDescription>
                  All disks of this server are erased. This cannot be undone, and there is no copy to restore from.{" "}
                  {s.state === "installing" ? "The installation is cancelled and not charged." : s.deliveredAt ? "The charge ends now." : "Nothing was charged."}
                </DialogDescription>
              </DialogHeader>
              <div className="grid gap-2">
                <Label htmlFor="return-name">Type {s.name} to confirm</Label>
                <Input id="return-name" autoComplete="off" spellCheck={false} value={typed} onChange={(e) => setTyped(e.target.value)} />
              </div>
              <DialogFooter>
                <Button type="button" variant="outline" onClick={close}>Cancel</Button>
                <Button type="submit" variant="destructive" disabled={typed !== s.name || giveBack.isPending}>
                  {giveBack.isPending ? "Returning…" : "Erase and return"}
                </Button>
              </DialogFooter>
            </form>
          )}
        </DialogContent>
      </Dialog>
    </>
  )
}
