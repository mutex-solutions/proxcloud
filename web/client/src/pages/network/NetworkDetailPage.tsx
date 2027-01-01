import { useState } from "react"
import { Link, useParams, useSearchParams } from "react-router-dom"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Plus, Trash2 } from "lucide-react"
import { DetailItem, DetailList } from "@/components/detail-list"
import { PageHeader } from "@/components/layout/PageHeader"
import { StatusBadge } from "@/components/status-badge"
import {
  Breadcrumb, BreadcrumbItem, BreadcrumbLink, BreadcrumbList, BreadcrumbPage, BreadcrumbSeparator,
} from "@/components/ui/breadcrumb"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Skeleton } from "@/components/ui/skeleton"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { apiFetch, type CloudScope } from "@/lib/api"
import { useCloudFeatures, useCloudResource, useCloudScope, useLocations, useNetworkServers, useProjectId, useServiceScope, useUIMenu } from "@/lib/hooks"
import type { CloudResource } from "@/lib/types"
import { ConnectionsTab } from "./ConnectionsTab"
import { isCustomerGatewayNetwork, isPeeringConflict, isPrivateNetwork, networkName, networkStatus } from "./networkFields"

function NetworkBreadcrumb({ pid, name }: { pid: string; name?: string }) {
  return (
    <Breadcrumb>
      <BreadcrumbList>
        <BreadcrumbItem>
          <BreadcrumbLink asChild>
            <Link to={`/p/${pid}/networks`}>Networks</Link>
          </BreadcrumbLink>
        </BreadcrumbItem>
        {name ? (
          <>
            <BreadcrumbSeparator />
            <BreadcrumbItem>
              <BreadcrumbPage>{name}</BreadcrumbPage>
            </BreadcrumbItem>
          </>
        ) : null}
      </BreadcrumbList>
    </Breadcrumb>
  )
}

export default function NetworkDetailPage() {
  const pid = useProjectId()
  const { resourceId = "" } = useParams()
  const { data: network, isLoading, error } = useCloudResource(pid, resourceId)
  const customerGateway = isCustomerGatewayNetwork(network)
  const scope = useCloudScope(pid)
  const ownScope = useServiceScope(pid, network?.serviceId)
  const { data: init } = useUIMenu(pid)
  const canShowSubnets = !customerGateway && !!scope && init?.features?.[scope.serviceId]?.includes("subnets")
  const gatewayScope = ownScope?.serviceId === network?.serviceId ? ownScope : undefined
  const servers = useNetworkServers(pid, customerGateway ? resourceId : undefined, gatewayScope)
  const locations = useLocations(pid)
  const canCreateGateway = !!gatewayScope && init?.features?.[gatewayScope.serviceId]?.includes("customerGateway") &&
    locations.data?.some((l) => l.serviceId === gatewayScope.serviceId && l.resourceTypes?.includes("SERVER"))
  const features = useCloudFeatures(pid, network?.serviceId)
  const [tab, setTab] = useState("overview")
  const [search, setSearch] = useSearchParams()

  if (isLoading || (!network && !error)) {
    return (
      <>
        <PageHeader title="Network" eyebrow="Network" breadcrumb={<NetworkBreadcrumb pid={pid} />} />
        <div className="grid gap-3">
          <Skeleton className="h-9 w-64" />
          <Skeleton className="h-64" />
        </div>
      </>
    )
  }
  if (error || !network) {
    return (
      <>
        <PageHeader title="Network" eyebrow="Network" breadcrumb={<NetworkBreadcrumb pid={pid} />} />
        <div className="border bg-card p-6 text-sm text-muted-foreground">
          {(error as Error | null)?.message ?? "Network not found."}
        </div>
      </>
    )
  }

  const net = (network.data?.network ?? {}) as Record<string, unknown>
  const subnets = (net.subnets as string[] | undefined) ?? []
  const netId = (net.id as string) ?? network.externalId ?? ""
  // A connection needs the gateway of the platform, which the API checks too.
  const hasPeering = !customerGateway && features.has("networkPeering") && isPrivateNetwork(network)
  const connectionSearch = new URLSearchParams(search)
  connectionSearch.set("tab", "connections")

  return (
    <>
      <PageHeader
        title={networkName(network)}
        eyebrow="Network"
        description="Details and servers of this network."
        breadcrumb={<NetworkBreadcrumb pid={pid} name={networkName(network)} />}
      />

      <div className="mb-5 flex items-center gap-3">
        <StatusBadge status={networkStatus(network)} />
      </div>

      <Tabs value={hasPeering && search.get("tab") === "connections" ? "connections" : tab} onValueChange={(value) => {
        if (value === "connections") setSearch(connectionSearch, { replace: true })
        else {
          setTab(value)
          if (search.get("tab") === "connections") {
            const next = new URLSearchParams(search)
            next.delete("tab")
            setSearch(next, { replace: true })
          }
        }
      }}>
        <div className="-mx-1 overflow-x-auto border-b border-border px-1 pb-1">
          <TabsList variant="line" className="w-max">
            <TabsTrigger value="overview">Overview</TabsTrigger>
            <TabsTrigger value="servers">Servers</TabsTrigger>
            {canShowSubnets && <TabsTrigger value="subnets">Subnets</TabsTrigger>}
            {hasPeering && <TabsTrigger value="connections">Connections</TabsTrigger>}
          </TabsList>
        </div>

        <TabsContent value="overview" className="mt-4">
          <Card className="max-w-3xl gap-0 overflow-hidden py-0">
            <h2 className="text-eyebrow flex min-h-11 items-center border-b border-border-strong px-5 py-2">Details</h2>
            <div className="p-5">
              <DetailList>
                <DetailItem label="Status"><StatusBadge status={networkStatus(network)} /></DetailItem>
                {netId ? <DetailItem label="Network ID" mono copy={netId}>{netId}</DetailItem> : null}
                <DetailItem label={subnets.length > 1 ? "Subnets" : "Subnet"} mono={subnets.length > 0}>
                  {subnets.length ? (
                    <span className="grid gap-0.5">{subnets.map((sn) => <span key={sn}>{sn}</span>)}</span>
                  ) : "—"}
                </DetailItem>
                <DetailItem label="Gateway" mono={!!net.gateway && !customerGateway} copy={(net.gateway as string) || undefined}>
                  {customerGateway ? <>Your own server{net.gateway ? `, ${net.gateway}` : ""}</> : (net.gateway as string) || "—"}
                </DetailItem>
                {customerGateway ? (
                  <DetailItem label="Outbound internet">Managed by your gateway server</DetailItem>
                ) : (
                  <>
                    <DetailItem label="Outbound internet">{net.snat ? "Yes, through the gateway (SNAT)" : "No"}</DetailItem>
                    {/* The router is the project's own; the name its operator gave the zone behind it is not the customer's to read. */}
                    <DetailItem label="Routing">Project router</DetailItem>
                  </>
                )}
              </DetailList>
              {customerGateway ? (
                servers.isSuccess && servers.data.result && !servers.data.result.some((s) => s.data?.server?.gateway === true) && (
                  <div className="mt-4 grid justify-items-start gap-2 border-t pt-4 text-sm">
                    <p>No gateway server is attached. Servers on this network cannot reach the internet without one.</p>
                    {canCreateGateway && <Button size="sm" asChild>
                      <Link to={`/p/${pid}/servers/new?gatewayNetwork=${encodeURIComponent(resourceId)}`}>Create gateway server</Link>
                    </Button>}
                  </div>
                )
              ) : (
                <p className="mt-4 text-xs text-muted-foreground">
                  The project router routes between all of this project's networks and subnets. Other projects cannot reach them{hasPeering ? " unless you connect the networks" : ""}.
                </p>
              )}
            </div>
          </Card>
        </TabsContent>

        <TabsContent value="servers" className="mt-4">
          <NetworkServers pid={pid} resourceId={resourceId} scope={customerGateway ? gatewayScope : scope} />
        </TabsContent>

        {canShowSubnets && (
          <TabsContent value="subnets" className="mt-4">
            <SubnetsTab pid={pid} network={network} connectionsSearch={hasPeering ? `?${connectionSearch}` : undefined} />
          </TabsContent>
        )}
        {hasPeering && (
          <TabsContent value="connections" className="mt-4">
            <ConnectionsTab key={network.id} pid={pid} network={network} />
          </TabsContent>
        )}
      </Tabs>
    </>
  )
}

// Servers attached to this network — cloud action GET_SERVERS → data.result: CloudResource[].
function NetworkServers({ pid, resourceId, scope }: { pid: string; resourceId: string; scope: CloudScope | undefined }) {
  const { data, isLoading, error } = useNetworkServers(pid, resourceId, scope)

  if (isLoading) return <Skeleton className="h-40" />
  if (error || !data) {
    return (
      <div className="border bg-card p-6 text-sm text-muted-foreground">{(error as Error)?.message ?? "The servers of this network cannot be read while its location is switched off."}</div>
    )
  }
  const servers = data.result ?? []
  return (
    <Card>
      <CardContent className="pt-6">
        {servers.length ? (
          <ul className="grid gap-2 text-sm">
            {servers.map((s) => (
              <li key={s.id} className="flex flex-wrap items-center justify-between gap-2 border-b pb-2 last:border-0">
                <Link className="inline-block py-1 font-medium hover:underline" to={`/p/${pid}/servers/${s.id}`}>
                  {(s.data?.server?.name as string) ?? s.id}
                </Link>
                <div className="flex flex-wrap items-center gap-2">
                  {s.data?.server?.gateway === true && <Badge variant="secondary">Gateway server</Badge>}
                  <StatusBadge status={(s.data?.server?.status as string) ?? s.status} />
                </div>
              </li>
            ))}
          </ul>
        ) : (
          <p className="py-4 text-center text-sm text-muted-foreground">No servers attached to this network.</p>
        )}
      </CardContent>
    </Card>
  )
}

// SubnetsTab: a network's subnets live on its own row (data.network.subnetDetails). Routing between
// them and between the project's networks is the zone's job; a tenant only decides on outbound SNAT.
// A row made before v0.8.2 that no sync or subnet action has rewritten has no subnetDetails, only the cidr, gateway
// and snat of the one subnet it was created with.
type SubnetRow = { cidr: string; gateway?: string; snat?: boolean }

function SubnetsTab({ pid, network, connectionsSearch }: { pid: string; network: CloudResource; connectionsSearch?: string }) {
  const scope = useCloudScope(pid)
  const qc = useQueryClient()
  const net = network.data?.network
  const rows = (net?.subnetDetails ?? (net?.cidr ? [{ cidr: net.cidr, gateway: net.gateway, snat: net.snat }] : [])) as SubnetRow[]
  const [addOpen, setAddOpen] = useState(false)
  const [cidr, setCidr] = useState("")
  const [toDelete, setToDelete] = useState<string | null>(null)
  const act = useMutation({
    mutationFn: (p: { action: string; data: Record<string, unknown> }) =>
      apiFetch(`/project/${pid}/cloud/${network.id}/action`, { method: "POST", cloud: scope, body: p }),
    onSuccess: () => {
      toast.success("Network updated")
      setAddOpen(false)
      setCidr("")
      setToDelete(null)
      void qc.invalidateQueries({ queryKey: ["cloud-resource", pid, network.id] })
      void qc.invalidateQueries({ queryKey: ["cloud", pid, "NETWORK"] })
    },
    onError: (e: Error) => { if (!connectionsSearch || !isPeeringConflict(e)) toast.error(e.message) },
  })
  const conflict = connectionsSearch && isPeeringConflict(act.error) && (
    <p role="alert" className="text-sm text-destructive-text">
      {act.error.message}. <Link className="underline" to={connectionsSearch}>Open Connections</Link>
    </p>
  )
  return (
    <>
      <div className="mb-3 flex items-center justify-between gap-2">
        <span className="text-eyebrow">Subnets</span>
        <Button size="sm" onClick={() => { act.reset(); setAddOpen(true) }}>
          <Plus className="size-4" /> Add subnet
        </Button>
      </div>
      <div className="overflow-hidden border bg-card">
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              <TableHead>CIDR</TableHead>
              <TableHead>Gateway</TableHead>
              <TableHead>Outbound internet (SNAT)</TableHead>
              <TableHead className="w-20" />
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map((r) => (
              <TableRow key={r.cidr}>
                <TableCell className="font-mono text-xs">{r.cidr}</TableCell>
                <TableCell className="font-mono text-xs">{r.gateway || "—"}</TableCell>
                <TableCell>
                  <Checkbox
                    aria-label={`Outbound internet for ${r.cidr}`}
                    checked={!!r.snat}
                    disabled={act.isPending}
                    onCheckedChange={(v) => act.mutate({ action: "SET_SNAT", data: { cidr: r.cidr, snat: v === true } })}
                  />
                </TableCell>
                <TableCell className="text-right">
                  <Button
                    variant="ghost"
                    size="icon-sm"
                    disabled={rows.length < 2}
                    onClick={() => { act.reset(); setToDelete(r.cidr) }}
                    aria-label={`Delete subnet ${r.cidr}`}
                  >
                    <Trash2 className="size-4 text-muted-foreground" />
                  </Button>
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </div>
      <p className="mt-2 text-xs text-muted-foreground">
        Switching outbound internet off takes up to a minute, and works only when your operator has installed the
        clean-up script on the site's Proxmox nodes. <Link className="underline" to="/docs/guides/networks#subnets-and-routing">Learn more</Link>
      </p>
      <Dialog open={addOpen} onOpenChange={setAddOpen} hasDraft={!!cidr}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Add subnet</DialogTitle>
            <DialogDescription>Leave the CIDR empty to take the next free /24 of the provider's pool.</DialogDescription>
          </DialogHeader>
          <div className="grid gap-2">
            <Label htmlFor="sn-cidr">CIDR (optional)</Label>
            <Input id="sn-cidr" value={cidr} onChange={(e) => setCidr(e.target.value)} placeholder="auto" className="font-mono" />
          </div>
          {conflict}
          <DialogFooter>
            <Button variant="outline" onClick={() => setAddOpen(false)}>
              Cancel
            </Button>
            <Button
              disabled={act.isPending}
              onClick={() => act.mutate({ action: "ADD_SUBNET", data: { ...(cidr.trim() ? { cidr: cidr.trim() } : {}) } })}
            >
              {act.isPending ? "Adding…" : "Add subnet"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
      <Dialog open={!!toDelete} onOpenChange={(o) => !o && setToDelete(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete subnet</DialogTitle>
            <DialogDescription>Delete subnet {toDelete}? It must have no servers on it.</DialogDescription>
          </DialogHeader>
          {conflict}
          <DialogFooter>
            <Button variant="outline" onClick={() => setToDelete(null)}>
              Cancel
            </Button>
            <Button
              variant="destructive"
              disabled={act.isPending}
              onClick={() => toDelete && act.mutate({ action: "REMOVE_SUBNET", data: { cidr: toDelete } })}
            >
              {act.isPending ? "Deleting…" : "Delete subnet"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
