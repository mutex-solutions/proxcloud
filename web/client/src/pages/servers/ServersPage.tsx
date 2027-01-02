import { useContext, useMemo, useState } from "react"
import { Link, useNavigate } from "react-router-dom"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import { CircleAlert, MoreHorizontal, Play, Plus, RefreshCw, RotateCw, Server, Square, Trash2 } from "lucide-react"
import { FirewallNotEnforcingBanner } from "@/components/firewall-banner"
import { PageHeader } from "@/components/layout/PageHeader"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { EmptyState } from "@/components/empty-state"
import { LoadMore } from "@/components/load-more"
import { LoadError } from "@/components/load-error"
import { StatusBadge } from "@/components/status-badge"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { apiFetch, type CloudScope } from "@/lib/api"
import { LocationContext, useCloudCursorList, useCloudFeatures, useCloudScope, useCloudRight, useProjectId, useCanCreate } from "@/lib/hooks"
import { timeAgo } from "@/lib/format"
import type { CloudResource } from "@/lib/types"
import { useServerApp } from "@/pages/platform/apps/apps"
import { Badge } from "@/components/ui/badge"
import { Checkbox } from "@/components/ui/checkbox"
import { WhileMayManage } from "@/components/while-allowed"
import {
  serverAddresses, serverBuilding, serverFlavor, serverFlavorParts, serverIPs, serverName, serverStatus, useServerCluster, type ServerCluster,
} from "./serverFields"

// Whose machine a server is, with the way to the cluster's page. The API refuses to delete it there (409).
export function ClusterMachine({ of }: { of: ServerCluster }) {
  return (
    <>
      Machine of Kubernetes cluster{" "}
      {of.page ? <Link className="underline underline-offset-4" to={of.page} onClick={(e) => e.stopPropagation()}>{of.name}</Link> : of.name}
    </>
  )
}

// Shown in every server delete dialog. Data volumes outlive the server and stay billed, unless ticked here.
// Backups do not outlive it, which is easy to miss in a sentence, so they get their own warning.
export function ServerDeleteVolumes({ checked, onChange }: { checked: boolean; onChange: (v: boolean) => void }) {
  const backups = useCloudFeatures(useProjectId()).has("serverBackups")
  return (
    <>
    {backups && (
      <Alert variant="destructive">
        <Trash2 />
        <AlertTitle>Its backups are deleted too</AlertTitle>
        <AlertDescription>
          Every backup of this server goes with it and none can be restored afterwards. If you may need an older
          state, restore it and copy what you need off the server first.
        </AlertDescription>
      </Alert>
    )}
    <Alert>
      <CircleAlert />
      <AlertTitle>Data volumes are kept by default</AlertTitle>
      <AlertDescription className="grid gap-2">
        <span>The boot disk goes with the server. Other volumes stay in this project, detached and still billed.</span>
        <span>If a request to keep volumes is refused after it starts, ask your operator to check high availability (HA)
          protection before trying again.</span>
        <label className="flex items-center gap-2">
          <Checkbox checked={checked} onCheckedChange={(v) => onChange(v === true)} />
          Also delete this server's volumes
        </label>
      </AlertDescription>
    </Alert>
    </>
  )
}

// Quick actions verified against internal/cloud/providers/write.go (TypeServer Action switch):
// START / STOP / SOFTREBOOT take no data; DELETE = DELETE /project/{pid}/cloud/{id} → 202.
type PendingRow = {
  id: string
  name: string
  label: string
} & ({ action: "START" | "STOP" | "SOFTREBOOT" } | ({ action: "DELETE" } & DeleteTarget))

type DeleteTarget = { pid: string; id: string; scope?: CloudScope; deleteVolumes: boolean }
const deletingKey = (pid: string, id: string) => `${pid}/${id}`

const ACTION_VERB: Record<PendingRow["action"], string> = {
  START: "Start",
  STOP: "Stop",
  SOFTREBOOT: "Reboot",
  DELETE: "Delete",
}

export function ServersPage() {
  const pid = useProjectId()
  const canCreate = useCanCreate("SERVER")
  const canManage = useCloudRight(pid, "manage")
  const createURL = `/p/${pid}/servers/new${useContext(LocationContext)?.search ?? ""}`
  const scope = useCloudScope(pid)
  const serviceId = scope?.serviceId, region = scope?.region
  const navigate = useNavigate()
  const qc = useQueryClient()
  const {
    rows: all, isLoading, refetch, isFetching, error, hasNextPage, fetchNextPage, isFetchingNextPage, dataUpdatedAt,
  } = useCloudCursorList(pid, "SERVER", "", serverBuilding)
  // A load balancer's VM is managed on its own page; it still bills and counts as a server.
  const data = useMemo(() => all.filter((r) => !r.data?.server?.loadBalancerId), [all])
  const clusterOf = useServerCluster(pid, data, dataUpdatedAt)
  const appOf = useServerApp(pid)
  const [pending, setPending] = useState<PendingRow | null>(null)
  // History can reuse this list across projects at the same location.
  if (pending?.action === "DELETE" &&
    (pending.pid !== pid || pending.scope?.serviceId !== serviceId || pending.scope?.region !== region)) {
    setPending(null)
  }

  const invalidate = () =>
    setTimeout(() => void qc.invalidateQueries({ queryKey: ["cloud", pid, "SERVER"] }), 1500)

  const act = useMutation({
    mutationFn: (p: { id: string; action: string }) =>
      apiFetch(`/project/${pid}/cloud/${p.id}/action`, {
        method: "POST",
        body: { action: p.action },
        cloud: scope,
      }),
    onSuccess: (_d, p) => {
      toast.success(`${ACTION_VERB[p.action as PendingRow["action"]] ?? p.action} requested`)
      invalidate()
    },
    onError: (e: Error) => toast.error(e.message),
  })

  // The delete answers once the VM is destroyed, seconds later: until the list drops the row it
  // reads "Deleting", not the "Active" of the row's last read.
  const [deletingIds, setDeletingIds] = useState<Set<string>>(new Set())
  const markDeleting = (pid: string, id: string, on: boolean) =>
    setDeletingIds((s) => {
      const next = new Set(s)
      const key = deletingKey(pid, id)
      if (on) next.add(key)
      else next.delete(key)
      return next
    })
  const del = useMutation({
    mutationFn: ({ pid, id, scope, deleteVolumes }: DeleteTarget) =>
      apiFetch(`/project/${pid}/cloud/${id}${deleteVolumes ? "?deleteVolumes=true" : ""}`, { method: "DELETE", cloud: scope }),
    onMutate: ({ pid, id }) => markDeleting(pid, id, true),
    onSuccess: () => toast.success("Server deletion requested"),
    onError: (e: Error) => toast.error(e.message),
    // Each delete clears its own mark once the list has been read again: by then the row is gone,
    // or, when the destroy failed partway, it shows the state the server is really in. Several
    // deletes in flight each carry their own id.
    onSettled: async (_d, _e, { pid, id }) => {
      await qc.invalidateQueries({ queryKey: ["cloud", pid, "SERVER"] })
      markDeleting(pid, id, false)
    },
  })

  const runPending = () => {
    if (!pending) return
    if (pending.action === "DELETE") del.mutate(pending)
    else act.mutate({ id: pending.id, action: pending.action })
    setPending(null)
  }

  const columns = useMemo<ColumnDef<CloudResource, any>[]>(
    () => [
      {
        id: "name",
        accessorFn: (r) => serverName(r),
        header: sortableHeader("Name"),
        cell: ({ row, getValue }) => {
          const cluster = clusterOf(row.original)
          const app = appOf(row.original.id)
          return (
            <>
              <Link
                className="inline-block py-1 font-medium hover:underline"
                to={`/p/${pid}/servers/${row.original.id}`}
                onClick={(e) => e.stopPropagation()}
              >
                {getValue()}
              </Link>
              {cluster ? <p className="text-xs text-muted-foreground"><ClusterMachine of={cluster} /></p> : null}
              {app ? (
                <p className="text-xs text-muted-foreground">
                  App: <Link className="underline underline-offset-4" to={`/p/${pid}/apps/${app.id}`} onClick={(e) => e.stopPropagation()}>{app.name}</Link>
                </p>
              ) : null}
            </>
          )
        },
      },
      {
        id: "status",
        accessorFn: (r) => serverStatus(r) ?? "",
        header: sortableHeader("Status"),
        cell: ({ row, getValue }) => <StatusBadge status={deletingIds.has(deletingKey(pid, row.original.id)) ? "DELETING" : getValue()} />,
      },
      {
        id: "flavor",
        accessorFn: (r) => serverFlavor(r),
        header: "Flavor",
        // The name and the size each on a line of their own: one line wrapped mid-size in a narrow column.
        cell: ({ row }) => {
          const { name, spec } = serverFlavorParts(row.original)
          if (!name) return <span className="text-sm text-muted-foreground">—</span>
          return (
            <div className="grid gap-0.5 text-sm">
              <span>{name}</span>
              {spec ? <span className="text-xs text-muted-foreground">{spec}</span> : null}
            </div>
          )
        },
      },
      {
        id: "ips",
        accessorFn: (r) => serverIPs(r).join(", "),
        header: "IP addresses",
        // One address a line, private first; the public one says so.
        cell: ({ row }) => {
          const addrs = serverAddresses(row.original)
          if (!addrs.length) return <span className="text-sm text-muted-foreground">—</span>
          return (
            <div className="grid gap-1 font-mono text-[0.8125rem]">
              {addrs.map((a) => (
                <span key={`${a.network}-${a.addr}`} className="flex flex-wrap items-center gap-x-2">
                  {a.addr}
                  {a.public ? <Badge variant="outline">Public</Badge> : null}
                </span>
              ))}
            </div>
          )
        },
      },
      {
        id: "created",
        accessorFn: (r) => r.info?.createdAt ?? r.createdAt ?? "",
        header: sortableHeader("Created"),
        cell: ({ getValue }) => (
          <span className="text-sm text-muted-foreground">{timeAgo(getValue())}</span>
        ),
      },
      {
        id: "actions",
        header: () => null,
        enableSorting: false,
        cell: ({ row }) => {
          const r = row.original
          const name = serverName(r)
          const status = serverStatus(r)
          return (
            <div className="text-right" onClick={(e) => e.stopPropagation()}>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="ghost" size="icon-sm" aria-label={`Actions for ${name}`}>
                    <MoreHorizontal className="size-4" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  <DropdownMenuItem
                    disabled={status === "ACTIVE"}
                    onClick={() => setPending({ id: r.id, name, action: "START", label: `start "${name}"` })}
                  >
                    <Play className="size-4" /> Start
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    disabled={status === "SHUTOFF"}
                    onClick={() => setPending({ id: r.id, name, action: "STOP", label: `stop "${name}"` })}
                  >
                    <Square className="size-4" /> Stop
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    onClick={() =>
                      setPending({ id: r.id, name, action: "SOFTREBOOT", label: `reboot "${name}"` })
                    }
                  >
                    <RotateCw className="size-4" /> Reboot
                  </DropdownMenuItem>
                  {clusterOf(r) || appOf(r.id) ? null : (
                    <>
                      <DropdownMenuSeparator />
                      <DropdownMenuItem
                        variant="destructive"
                        onClick={() =>
                          setPending({
                            id: r.id,
                            name,
                            action: "DELETE",
                            pid,
                            scope: serviceId && region ? { serviceId, region } : undefined,
                            deleteVolumes: false,
                            label: `delete "${name}" — this cannot be undone`,
                          })
                        }
                      >
                        <Trash2 className="size-4" /> Delete
                      </DropdownMenuItem>
                    </>
                  )}
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          )
        },
      },
    ],
    [pid, serviceId, region, deletingIds, clusterOf, appOf],
  )

  return (
    <WhileMayManage pid={pid}>
      <PageHeader
        title="Servers"
        eyebrow="Compute"
        description="Virtual machines running in this project."
        actions={
          <>
            <Button variant="outline" size="sm" onClick={() => void refetch()} disabled={isFetching} aria-label="Refresh">
              <RefreshCw className={isFetching ? "size-4 animate-spin" : "size-4"} />
            </Button>
            {canCreate && <Button size="sm" asChild>
              <Link to={createURL}>
                <Plus className="size-4" /> Create server
              </Link>
            </Button>}
          </>
        }
      />

      <FirewallNotEnforcingBanner pid={pid} />

      {error && !data.length ? (
        <LoadError subject="servers" error={error as Error} retry={refetch} />
      ) : !isLoading && !data.length && !hasNextPage ? (
        <EmptyState
          resourceType="SERVER"
          icon={Server}
          title="No servers yet"
          hint="Create your first virtual machine — it will boot in this project's region."
          action={canCreate &&
            <Button asChild>
              <Link to={createURL}>
                <Plus className="size-4" /> Create server
              </Link>
            </Button>
          }
        />
      ) : (
        <>
          <DataTable
            columns={columns}
            data={data}
            isLoading={isLoading}
            error={error as Error | null}
            pagination={false}
            readOnly={!canManage}
            onRowClick={(r) => navigate(`/p/${pid}/servers/${r.id}`)}
          />
          <LoadMore
            hasNextPage={hasNextPage}
            isFetching={isFetchingNextPage}
            onClick={() => void fetchNextPage()}
            count={data.length}
            noun="server"
          />
        </>
      )}

      <Dialog open={!!pending} onOpenChange={(o) => !o && setPending(null)} hasDraft={pending?.action === "DELETE" && pending.deleteVolumes}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{pending ? ACTION_VERB[pending.action] : ""} server</DialogTitle>
            <DialogDescription>Are you sure you want to {pending?.label}?</DialogDescription>
          </DialogHeader>
          {pending?.action === "DELETE" && (
            <ServerDeleteVolumes
              checked={pending.deleteVolumes}
              onChange={(deleteVolumes) => setPending((p) => p === pending ? { ...pending, deleteVolumes } : p)}
            />
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setPending(null)}>
              Cancel
            </Button>
            <Button
              variant={pending?.action === "DELETE" ? "destructive" : "default"}
              onClick={runPending}
            >
              {pending ? ACTION_VERB[pending.action] : "Confirm"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </WhileMayManage>
  )
}
