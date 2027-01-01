// Managed Databases (dbaas provider) — list/create/manage database clusters. The cloud scope
// for cluster CRUD is a DBAAS location (the create wizard offers a picker when the project has
// more than one); the engine/version catalog comes from the dbaas service DTO. The database
// runs on platform-owned infrastructure and its endpoint is a MetalLB address in a services
// subnet reachable over the project's normal egress — no network is picked. Actions map to Go
// cloud_dbaas.go: create (optionally restoring from a backup) / delete + GET_CONNECTION_INFO /
// RESIZE / RESIZE_STORAGE / SCALE_REPLICAS / RESTART / RESET_PASSWORD / SET_ALLOWED_CIDRS /
// UPGRADE / UPDATE_SYSTEM_IMAGE / SET_AUTOSCALE / SET_SSO / SET_CUSTOM_DOMAIN / MANAGE_ACCESS / RESET_USER_PASSWORD /
// GET_LOGS / SET_PARAMETERS / SET_READ_ENDPOINT / SET_BACKUP / CREATE_BACKUP / LIST_BACKUPS /
// SET_INDEX_POLICIES / LIST_EXTENSIONS / ENABLE_EXTENSION / DISABLE_EXTENSION / SET_POSTGRESQL_OPTIONS / SET_MARIADB_PLUGINS /
// LIST_UNMANAGED_USERS / REMOVE_UNMANAGED_USER.
import { useCallback, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react"
import { Link, useLocation, useNavigate, useParams, useSearchParams } from "react-router-dom"
import {
  completedBackups, confirmRestoreSource, offeredReplicas, restoreIdentity, restoreSourcesFor,
  sameRestoreSource, type RestoreSource,
} from "./databaseRestore"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import {
  ArrowLeft, Check, Copy, DatabaseZap, Eye, EyeOff, Loader2, MoreHorizontal, Plus, RefreshCw, Settings2, Trash2,
} from "lucide-react"
import { CidrsDialog } from "@/components/cidrs-dialog"
import { MaintenanceAccess } from "@/components/maintenance-access"
import { PageHeader } from "@/components/layout/PageHeader"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { EmptyState } from "@/components/empty-state"
import { StatusBadge } from "@/components/status-badge"
import { Badge } from "@/components/ui/badge"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { Input } from "@/components/ui/input"
import { Textarea } from "@/components/ui/textarea"
import { Label } from "@/components/ui/label"
import {
  Select, SelectContent, SelectItem, SelectTrigger, SelectValue,
} from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"
import { WhileMayManage } from "@/components/while-allowed"
import { ApiError, apiFetch, type CloudScope } from "@/lib/api"
import { firstTry, submissionFor, uncertainCreate, type Submission } from "@/lib/create-key"
import { fmtDateTime, timeAgo } from "@/lib/format"
import { DatabaseBackups, LastGoodBackup } from "./DatabaseBackups"
import { DatabaseExtensions } from "./DatabaseExtensions"
import { DatabaseUnmanagedUsers } from "./DatabaseUnmanagedUsers"
import { IDENT_RE, runtimeChoices } from "./runtimePolicy"
import { backupCeiling, backupLocation, closesConnections } from "./backupPolicy"
import { backUpFirst } from "./backupRuns"
import { LocationContext, locationName, useCloudRight, useListLocation, useLocations, useProjectId, useProjectServices } from "@/lib/hooks"
import type { CloudResource, DatabaseEngineOffer, DatabaseLimits, Location, ProjectService } from "@/lib/types"

type Db = Record<string, any>
type IndexName = { database: string; name: string }
type ImagePreview = { reason: string; indexes: (IndexName & { table: string; size: number; noRows?: boolean })[] }
type MissingIndex = IndexName & { reason: string; ended: boolean }

// An instance that does not follow its primary, as the row names it (dbaas/instances.go).
type StuckInstance = { name: string; since: string; reason: string; rebuild: boolean }

// How full the disk of each instance is, as the row says it (dbaas/diskuse.go). An instance that is not listed is not known.
type DiskUse = {
  state: "ok" | "almost_full" | "full" | "unknown"
  message?: string
  instances?: { name: string; used_percent: number }[]
}

const DISK_READ_MS = 5 * 60_000 // the job databaseDisks

function diskUseText(disk: DiskUse, replicas: number): string {
  const each = disk.instances ?? []
  if (each.length === 0) return disk.state === "full" ? "Full" : "Not known"
  const list = replicas === 1 && each.length === 1 ? `${each[0].used_percent} %` : each.map((i) => `${i.name} ${i.used_percent} %`).join(", ")
  return each.length < replicas ? `${list}, the others are not known` : list
}

// The engine display catalog — keys mirror the backend's dbaas engine slugs (the offered set
// per provider comes from the service DTO's databaseEngines; unknown keys render as-is).
const ENGINES: Record<string, { label: string; hint?: string }> = {
  postgresql: { label: "PostgreSQL" },
  mysql: { label: "MySQL" },
  mariadb: { label: "MariaDB" },
  valkey: { label: "Valkey" },
  ferretdb: { label: "FerretDB", hint: "Mongo-compatible" },
  opensearch: { label: "OpenSearch", hint: "Search & analytics · HTTPS :9200" },
  kafka: { label: "Kafka", hint: "Event streaming (Strimzi) · SASL :9094" },
}
const engineLabel = (e: string) => ENGINES[e]?.label ?? e
// What a deletion does to the backups of an engine whose backups are files of the store.
const NO_RESTORE_AFTER_DELETE = "Its backups cannot be restored from this console after that. If you may need the data, restore one into a new database first, or make a dump."

// Per-action engine deny-sets — mirrors the FALSE entries of dbaas.Capabilities server-side
// (internal/cloud/dbaas/engines.go); actions absent here are engine-agnostic. Unknown engines
// show everything and let the server refuse.
const HIDDEN_ACTIONS: Record<string, Set<string>> = {
  UPGRADE: new Set(["valkey", "mariadb"]),
  // The operator does not copy the data of a MariaDB database to added instances.
  SCALE_REPLICAS: new Set(["mariadb"]),
  RESTART: new Set(["mysql", "valkey", "opensearch", "kafka"]),
  RESIZE_STORAGE: new Set(["valkey", "opensearch"]),
  RESET_PASSWORD: new Set(["valkey", "opensearch"]),
  // postgresql/mariadb/opensearch have a values-shaped user model in their pinned operator;
  // valkey manages ACL users on its own CR (users only — no logical databases). mysql's
  // ps-operator has no user/database CRDs at all.
  MANAGE_ACCESS: new Set(["mysql", "ferretdb", "kafka"]),
  // Caches and streams are not what customers restore, and neither pinned operator has an
  // object-store backup CR worth the surface.
  BACKUP: new Set(["valkey", "opensearch", "kafka"]),
  // Recovery into a NEW database: postgresql/ferretdb/mariadb bootstrap from the object store,
  // mysql applies a Restore of a named backup to the fresh cluster. Mirrors the RESTORE
  // capability server-side.
  RESTORE: new Set(["valkey", "opensearch", "kafka"]),
  // Only these three have a reader separate from the writer. Mirrors
  // dbaas.ReadEndpointEngines — without it the button offered an action the server refuses.
  SET_READ_ENDPOINT: new Set(["valkey", "ferretdb", "opensearch", "kafka"]),
}
const supports = (engine: string, action: string) => !HIDDEN_ACTIONS[action]?.has(engine)

// Engines whose access surface is USERS ONLY: opensearch binds roles instead of databases,
// valkey is one keyspace with ACL users. Everything else manages logical databases too.
const hasLogicalDatabases = (engine: string) => engine !== "opensearch" && engine !== "valkey"
// Engines that do not do what the general texts of this page say (docs/managed-dbaas.md, "What was tried of the other
// engines").
const ENGINE_WARNING: Record<string, string> = {
  mysql: "Do not use MySQL for now: its backups fail, and a restored database can say READY and be empty.",
  valkey: "Use Valkey as a cache only: a crash can lose its last writes.",
}
// What one instance does not do, where that is more than being away for a while.
const ONE_INSTANCE: Record<string, string> = {
  mysql: "After a restart, such as for a new size or after a crash, a database with one instance does not come back until your operator repairs it.",
  opensearch: "With one instance a new size, setting or version never takes effect, and after an upgrade the database takes no new index.",
}
const SEVERAL_INSTANCES: Record<string, string> = {
  valkey: "Keep one instance: with several, nothing takes over when a machine fails, many writes are refused, and going back to one can leave the database broken.",
  kafka: "Topics made with one broker keep one copy when you add brokers. Brokers cannot be removed again: a smaller number leaves them running, and new topics get one copy. For a database you depend on create one with three brokers from the start, where this location offers it.",
  opensearch: "With three instances all of this works, and you cannot go back to one.",
  ferretdb: "With several no confirmed write was lost in tests when a machine failed, but nobody could write until it was back. Going back to one keeps the data.",
}
// several: whether the location offers more than one instance. "" where the general texts are right.
const instancesNote = (engine: string, several: boolean) =>
  [ONE_INSTANCE[engine], several ? SEVERAL_INSTANCES[engine] : engine === "opensearch" && "Ask your operator for three."].filter(Boolean).join(" ")
// "High availability" only where another instance took over in a test. Two of Kafka or OpenSearch are no majority without
// each other, and brokers added to a Kafka database do not protect what it had.
const replicaLabel = (engine: string, n: number, scaling = false) => {
  if (n === 1) return "1 — single node"
  if (engine === "valkey") return `${n} — nothing takes over`
  const takesOver = engine === "kafka" ? n > 2 && !scaling : engine === "opensearch" ? n > 2 : engine !== "mysql" && engine !== "ferretdb"
  return takesOver ? `${n} — high availability` : `${n} instances`
}
// Their operators leave the volumes of a deleted database.
const disksStay = (engine: string) => (engine === "opensearch" || engine === "mysql"
  ? "Its disks are kept until the last database of this project at this location is deleted." : "")
const accessLabel = (engine: string) =>
  engine === "opensearch" ? "Users & roles" : engine === "valkey" ? "Users" : "Databases & users"

// Size presets (cpu / memory GiB) — no flavors here, the DB runs on platform-owned nodes.
const SIZE_PRESETS = [
  { key: "S", label: "Small", cpu: 1, memoryGiB: 2 },
  { key: "M", label: "Medium", cpu: 2, memoryGiB: 8 },
  { key: "L", label: "Large", cpu: 4, memoryGiB: 16 },
] as const

const ALLOWED_CIDRS_HELP =
  "Restricts which source addresses may reach the endpoint. Empty = no restriction. With Outbound internet " +
  "access (SNAT) enabled on your network, the connection may be translated. Your operator may also " +
  "translate it elsewhere. When that happens, the database sees the translated address, not your server's " +
  "own. Ask your operator which addresses reach the database and allow each translated IPv4 address as a " +
  "/32. Other customers may share those addresses, so keep the database password secret."

function database(r: CloudResource): Db {
  return (r.data?.database as Db) ?? {}
}

// The endpoint stays "" until the LB ingress IP is assigned — READY implies it exists, so the
// list polls while anything is not READY yet (unlike kubernetes there is no separate busy
// notion: a DEGRADED cluster keeps its endpoint and stops the polling via its next READY flip).
// UNKNOWN is settled too — the operator cannot report the state, which is not in-flight work,
// so it must neither poll forever nor show a permanent spinner (it renders a neutral badge).
function dbSettled(d: Db): boolean {
  const s = String(d.status ?? "")
  return s === "READY" || s === "DEGRADED" || s === "SUSPENDED" || s === "UNKNOWN"
}

// The instances that are ready, while they are fewer than the ones asked for; undefined otherwise, and when the row does
// not say. The status can read READY meanwhile: ArgoCD reports the revision before the change for a while.
function fewerReady(d: Db): number | undefined {
  return d.replicas_ready != null && Number(d.replicas_ready) < Number(d.replicas) ? Number(d.replicas_ready) : undefined
}

function endpointOf(d: Db): string {
  const host = String(d.endpoint ?? "")
  if (!host) return ""
  return d.port ? `${host}:${d.port}` : host
}

function computeOf(d: Db): string {
  const parts = [
    d.cpu != null ? `${d.cpu} vCPU` : "",
    d.memory_gib != null ? `${d.memory_gib} GiB` : "",
  ].filter(Boolean)
  const n = Number(d.replicas) || 0
  return parts.join(" · ") + (parts.length && n > 1 ? ` × ${n}` : "")
}

function diskOf(d: Db): string {
  return d.storage_gib != null ? `${d.storage_gib} GiB disk` : ""
}

function sizeOf(d: Db): string {
  return [computeOf(d), diskOf(d)].filter(Boolean).join(" · ")
}

// Stable key for a location picker — the API array order is not stable, so never key by index.
const locKeyOf = (l: Location) => `${l.serviceId ?? ""}::${l.region ?? ""}`

// Dotted-numeric version compare, mirrors the server's upgrade-path check — "10.11" < "11.4",
// "9.6" < "10". Missing segments count as 0.
function versionGt(a: string, b: string): boolean {
  const as = a.split(".").map(Number)
  const bs = b.split(".").map(Number)
  for (let i = 0; i < Math.max(as.length, bs.length); i++) {
    const x = as[i] ?? 0
    const y = bs[i] ?? 0
    if (x !== y) return x > y
  }
  return false
}

async function copyText(value: string) {
  try {
    await navigator.clipboard.writeText(value)
    toast.success("Copied")
  } catch {
    toast.error("Copy failed — select and copy manually")
  }
}

// useDatabasesData is the shared data layer of the database LIST page and the per-cluster
// DETAIL page: dbaas locations/scopes, the (live read-through) cluster list query, the
// engine catalog lookups, and the optimistic cache patch.
function useDatabasesData(pid: string) {
  const qc = useQueryClient()
  // AppShell already loads this query and unmounts the route while it is
  // pending. Restarting a failed query on each remount loses the draft.
  const locations = useLocations(pid, { retryOnMount: false })
  const services = useProjectServices(pid)

  const dLocs = useMemo(
    () => (locations.data ?? []).filter((l) => l.provider === "dbaas" && l.serviceId && l.region && l.resourceTypes?.includes("DATABASE_CLUSTER")),
    [locations.data],
  )
  const dLoc = dLocs[0]
  const dScope: CloudScope | undefined =
    dLoc?.serviceId && dLoc?.region ? { serviceId: dLoc.serviceId, region: dLoc.region } : undefined

  // The dbaas service DTO — per service, so per location — carries the curated engine
  // catalog plus the size limits and StorageClass allowlist the create form needs.
  const serviceFor = useCallback(
    (serviceId?: string) => services.data?.find((s) => s.id === serviceId),
    [services.data],
  )
  const enginesFor = useCallback(
    (serviceId?: string): Record<string, DatabaseEngineOffer> => serviceFor(serviceId)?.databaseEngines ?? {},
    [serviceFor],
  )
  // The provider's pinned platform (chart) version — informational on the detail page.
  const platformVersionFor = useCallback(
    (serviceId?: string) => String(services.data?.find((s) => s.id === serviceId)?.databasePlatformVersion ?? ""),
    [services.data],
  )

  // A cached row records the dbaas service it lives on; rows synced before those fields
  // existed fall back to the first location (mirrors the kubernetes page).
  const rowServiceId = useCallback(
    (r: CloudResource) => r.serviceId || dLoc?.serviceId,
    [dLoc?.serviceId],
  )
  const rowScope = useCallback(
    (r: CloudResource): CloudScope | undefined => {
      const serviceId = r.serviceId || dLoc?.serviceId
      const region = r.region || dLocs.find((l) => l.serviceId === serviceId)?.region
      return serviceId && region ? { serviceId, region } : undefined
    },
    [dLoc?.serviceId, dLocs],
  )

  // Keep the list and its optimistic detail edits on the same location key.
  const location = useListLocation("DATABASE_CLUSTER")
  const queryKey = useMemo(() => ["cloud", pid, "DATABASE_CLUSTER", ...(location ? [location] : [])], [pid, location])
  const clusters = useQuery({
    queryKey,
    queryFn: () =>
      apiFetch<CloudResource[]>(`/project/${pid}/resource?type=DATABASE_CLUSTER${location}`, { method: "POST", cloud: dScope }),
    enabled: !!pid,
    // A database can stay READY while a volume fails to grow. Every engine has capacity readings, even before
    // the first warning. Poll at the job's interval while the page is visible.
    refetchInterval: (query) => {
      const rows = (query.state.data ?? []).map(database)
      if (rows.some((d) => !dbSettled(d) || fewerReady(d) != null || d.system_image_updating === true || d.index_rebuild === true ||
        d.mariadb_plugins?.status === "PENDING" || Object.values<{ status: string }>(d.postgresql_options ?? {}).some((o) => o.status === "APPLYING"))) return 15000
      return rows.length ? DISK_READ_MS : false
    },
  })

  const invalidate = useCallback(
    () => void qc.invalidateQueries({ queryKey: ["cloud", pid, "DATABASE_CLUSTER"] }),
    [qc, pid],
  )
  // Optimistic patch of a row's data.database after a successful action — the list query is the
  // single source both pages read; the next (live read-through) refetch overwrites with truth.
  const patchDatabase = useCallback(
    (id: string, patch: Record<string, any>) => {
      qc.setQueryData<CloudResource[]>(queryKey, (rows) =>
        rows?.map((r) =>
          r.id === id ? { ...r, data: { ...r.data, database: { ...(r.data?.database ?? {}), ...patch } } } : r,
        ),
      )
    },
    [qc, queryKey],
  )

  return { dLocs, dScope, clusters, locations, services, serviceFor, enginesFor, platformVersionFor, rowServiceId, rowScope, invalidate, patchDatabase }
}

export default function DatabasesPage() {
  const pid = useProjectId()
  return <ProjectDatabases key={pid} pid={pid} />
}

function ProjectDatabases({ pid }: { pid: string }) {
  const canManage = useCloudRight(pid, "manage")
  const navigate = useNavigate()
  const { dLocs, dScope, clusters, locations, services, serviceFor, enginesFor, rowScope, invalidate } = useDatabasesData(pid)
  const { data, isLoading, isError, error, refetch, isFetching } = clusters

  const [create, setCreate] = useState<{ restore?: InitialRestore; key?: string } | null>(null)
  const submission = useRef<Submission | null>(null)
  const initialRestore = create?.restore
  const [createLocKey, setCreateLocKey] = useState("")
  const serviceRows = services.data
  const locationRows = locations.data
  const restoreReadError = locations.isError || services.isError || isError
  const restoreSources = useMemo(() => !restoreReadError && data && locationRows && serviceRows
    ? restoreSourcesFor(pid, data, locationRows, serviceRows) : [], [pid, data, restoreReadError, locationRows, serviceRows])
  const checkingRestore = locations.isFetching || services.isFetching || isFetching

  // History may open the wizard before any query has resolved. Only ordinary
  // creates can default to the first location; an unresolved restore has no scope.
  const createLoc = initialRestore
    ? restoreSources.find((s) => s.id === initialRestore.sourceId && (initialRestore.snapshot === undefined ||
      (initialRestore.snapshot && sameRestoreSource(s, initialRestore.snapshot))))?.location
    : dLocs.find((l) => locKeyOf(l) === createLocKey) ?? (create ? undefined : dLocs[0])
  // Do not let a refresh reorder providers under an open form.
  const openCreate = () => {
    if (!createLoc) return
    setCreateLocKey(locKeyOf(createLoc))
    setCreate({})
  }
  const createScope: CloudScope | undefined =
    createLoc?.serviceId && createLoc?.region ? { serviceId: createLoc.serviceId, region: createLoc.region } : undefined
  const createEngines = useMemo(() => enginesFor(createLoc?.serviceId), [enginesFor, createLoc?.serviceId])
  const createSvc = serviceFor(createLoc?.serviceId)

  const [toDelete, setToDelete] = useState<CloudResource | null>(null)
  // Restore is a CREATE: the engines recover into a fresh instance, never in place. The detail
  // page's per-backup Restore button therefore links here with the source pinned, and the form
  // opens on the same path a customer would have taken by hand. Params are consumed once so a
  // reload does not reopen a half-filled form.
  const [listParams, setListParams] = useSearchParams()
  const link = useLocation()
  const [handled, setHandled] = useState<typeof link>()
  const fromHistory = listParams.has("restore") || listParams.has("backup")
  if (fromHistory && handled !== link) {
    setHandled(link)
    const ids = listParams.getAll("restore")
    const names = listParams.getAll("backup")
    const sourceId = ids.length === 1 && names.length <= 1 ? ids[0] : ""
    // A detail click and this page share the project list. Capture its
    // original identity even when a background read is still in flight.
    const expected = link.state?.restoreIdentity
    const matchesClick = expected === undefined || data?.some((r) => r.externalId === sourceId && restoreIdentity(r) === expected)
    const ready = data && locationRows && serviceRows
    const snapshot = !matchesClick || restoreReadError ? null : ready ? restoreSources.find((r) => r.id === sourceId) ?? null : undefined
    setCreate({ key: link.key, restore: { sourceId, backupName: names[0] ?? "", snapshot } })
  }
  useEffect(() => {
    if (!fromHistory) return
    const next = new URLSearchParams(listParams)
    for (const k of ["restore", "backup"]) next.delete(k)
    setListParams(next, { replace: true })
  }, [fromHistory, listParams, setListParams])

  const del = useMutation({
    mutationFn: (r: CloudResource) => apiFetch(`/project/${pid}/cloud/${r.id}`, { method: "DELETE", cloud: rowScope(r) }),
    onSuccess: () => {
      toast.success("Database deletion requested")
      setToDelete(null)
      setTimeout(invalidate, 1500)
    },
    onError: (e: Error) => toast.error(e.message),
  })

  // Only MariaDB rows say how their backups went.
  const showBackups = !!data?.some((r) => database(r).last_backup)
  const columns = useMemo<ColumnDef<CloudResource, any>[]>(
    () => [
      {
        id: "name",
        accessorFn: (r) => (database(r).name as string) || r.externalId || r.id,
        header: sortableHeader("Name"),
        cell: ({ row, getValue }) => (
          <button
            className="inline-block py-1 font-medium hover:underline"
            onClick={(e) => {
              e.stopPropagation()
              navigate(row.original.id)
            }}
          >
            {getValue()}
          </button>
        ),
      },
      {
        id: "engine",
        accessorFn: (r) => `${database(r).engine ?? ""} ${database(r).version ?? ""}`,
        header: sortableHeader("Engine"),
        cell: ({ row }) => {
          const d = database(row.original)
          return (
            <span>
              {engineLabel(String(d.engine ?? "")) || "—"}{" "}
              <span className="font-mono text-xs text-muted-foreground">{String(d.version ?? "")}</span>
            </span>
          )
        },
      },
      {
        id: "status",
        accessorFn: (r) => (database(r).status as string) ?? "",
        header: sortableHeader("Status"),
        cell: ({ row, getValue }) => (
          <div>
            <StatusBadge status={getValue() || undefined} />
            {database(row.original).storage_shortfall && <p className="mt-1 text-xs text-warning-text">Storage shortfall</p>}
          </div>
        ),
      },
      {
        id: "endpoint",
        accessorFn: (r) => endpointOf(database(r)),
        header: "Endpoint",
        cell: ({ row, getValue }) => {
          const ep = getValue() as string
          if (ep) return <span className="font-mono text-xs">{ep}</span>
          return dbSettled(database(row.original)) ? (
            <span className="text-xs text-muted-foreground">—</span>
          ) : (
            <span className="flex items-center gap-1.5 text-xs text-muted-foreground">
              <Loader2 className="size-3 animate-spin" /> Endpoint pending
            </span>
          )
        },
      },
      {
        id: "size",
        accessorFn: (r) => Number(database(r).cpu) || 0,
        header: sortableHeader("Size"),
        cell: ({ row }) => <span className="text-sm">{sizeOf(database(row.original)) || "—"}</span>,
      },
      ...(showBackups ? [{
        id: "backup",
        header: "Last good backup",
        cell: ({ row }) => <span className="text-sm"><LastGoodBackup db={database(row.original)} /></span>,
      } satisfies ColumnDef<CloudResource, any>] : []),
      {
        id: "created",
        accessorFn: (r) => (database(r).created_at as string) ?? r.createdAt ?? "",
        header: sortableHeader("Created"),
        cell: ({ getValue }) => <span className="text-sm text-muted-foreground">{timeAgo(getValue())}</span>,
      },
      {
        id: "actions",
        header: () => null,
        enableSorting: false,
        cell: ({ row }) => (
          <div className="text-right" onClick={(e) => e.stopPropagation()}>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button variant="ghost" size="icon-sm" aria-label="Database actions">
                  <MoreHorizontal className="size-4" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem onClick={() => navigate(row.original.id)}>
                  <Settings2 className="size-4" /> Manage
                </DropdownMenuItem>
                <DropdownMenuSeparator />
                <DropdownMenuItem variant="destructive" onClick={() => setToDelete(row.original)}>
                  <Trash2 className="size-4" /> Delete
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
        ),
      },
    ],
    [navigate, showBackups],
  )

  return (
    <WhileMayManage pid={pid}>
      <PageHeader
        title="Databases"
        eyebrow="Platform"
        description="Managed databases — provisioned and operated for you, reachable over a private endpoint."
        actions={
          <>
            <Button variant="outline" size="sm" onClick={() => {
              if (locations.isError) void locations.refetch()
              if (services.isError) void services.refetch()
              void refetch()
            }} disabled={isFetching} aria-label="Refresh">
              <RefreshCw className={isFetching ? "size-4 animate-spin" : "size-4"} />
            </Button>
            {canManage && <Button size="sm" onClick={openCreate} disabled={!dScope}>
              <Plus className="size-4" /> Create database
            </Button>}
          </>
        }
      />

      {!isLoading && !isError && !data?.length ? (
        <EmptyState
          resourceType="DATABASE_CLUSTER"
          icon={DatabaseZap}
          title="No databases yet"
          hint="Create a managed database — pick an engine and a size; the platform runs it for you."
          action={canManage &&
            <Button onClick={openCreate} disabled={!dScope}>
              <Plus className="size-4" /> Create database
            </Button>
          }
        />
      ) : (
        <DataTable
          columns={columns}
          data={data}
          isLoading={isLoading}
          error={isError ? (error as Error) : null}
          searchPlaceholder="Search databases…"
          readOnly={!canManage}
          onRowClick={(r) => navigate(r.id)}
        />
      )}

      {create && (
        <DatabaseFormDialog
          key={JSON.stringify([create.key, initialRestore])}
          pid={pid}
          scope={createScope}
          restoreSources={restoreSources.filter((s) => s.location.serviceId === createLoc?.serviceId && s.location.region === createLoc.region)}
          checkingRestore={checkingRestore}
          initialRestore={initialRestore}
          engines={createEngines}
          platformAccess={createSvc?.platform_access}
          limits={createSvc?.databaseLimits}
          storageClasses={createSvc?.databaseStorageClasses}
          maxReplicas={createSvc?.databaseMaxNewReplicas}
          placementNote={createSvc?.databasePlacementNote}
          locations={dLocs}
          locKey={createLoc ? locKeyOf(createLoc) : ""}
          onLocKey={setCreateLocKey}
          onClose={() => {
            setCreate(null)
            if (submission.current) invalidate() // sent and not confirmed: it can be in the list by now
            submission.current = null
          }}
          onSubmit={async (body) => {
            if (!createScope) throw new Error("Select a location first")
            const sent = submission.current = submissionFor(submission.current, [createScope, body])
            try {
              const saved = await apiFetch<CloudResource>(`/project/${pid}/cloud`, {
                method: "POST",
                body: { type: "DATABASE_CLUSTER", data: body },
                cloud: createScope,
                headers: { "Idempotency-Key": sent.key },
              })
              if (!saved?.id) throw new Error("Creation could not be confirmed. Refresh the list before trying again.")
              toast.success(`Database "${body.name}" is being created`)
            } catch (e) {
              const first = firstTry(e)
              if (first === "uncertain") throw new Error(uncertainCreate(body.name))
              if (first !== "running") throw e
              toast.info(`Database "${body.name}" is still being created`)
            }
            if (submission.current === sent) submission.current = null // not the next form's
            setCreate((current) => current === create ? null : current)
            invalidate()
          }}
        />
      )}

      <Dialog open={!!toDelete} onOpenChange={(o) => !o && setToDelete(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete database</DialogTitle>
            <DialogDescription>
              Delete "{toDelete ? (database(toDelete).name as string) || toDelete.externalId : ""}"? All data in the
              database is lost. This cannot be undone. {toDelete ? disksStay(String(database(toDelete).engine)) : ""}{toDelete && database(toDelete).engine === "mariadb" && NO_RESTORE_AFTER_DELETE}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setToDelete(null)}>Cancel</Button>
            <Button variant="destructive" onClick={() => toDelete && del.mutate(toDelete)} disabled={del.isPending}>
              {del.isPending ? "Deleting…" : "Delete"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </WhileMayManage>
  )
}

// ── database detail page (/p/:pid/databases/:resourceId) ─────────────────────
export function DatabaseClusterDetailPage() {
  const pid = useProjectId()
  const navigate = useNavigate()
  const { resourceId = "" } = useParams()
  const { clusters, services, locations, serviceFor, enginesFor, platformVersionFor, rowServiceId, rowScope, invalidate, patchDatabase } =
    useDatabasesData(pid)
  const resource = (clusters.data ?? []).find((r) => r.id === resourceId)
  const selection = useContext(LocationContext)
  const listPath = `/p/${pid}/databases${selection?.search ?? ""}`
  // A legacy row with no service ID must not become unambiguous just because the switch hid another provider.
  const all = useLocations(pid, { all: true, retryOnMount: false })
  const offer = resource && backupLocation(resource, all.data ?? [])
  // A stamped row still owns its history after the provider stops selling databases.
  const location = resource?.serviceId && resource.region ? rowScope(resource) : offer
  const rowLocation = location ?? (resource && rowScope(resource))
  const backupService = resource && serviceFor(location?.serviceId ?? rowServiceId(resource))
  const backupScope = !clusters.isError && !services.isError && !locations.isError && (!resource?.projectId || resource.projectId === pid) &&
    location?.serviceId === backupService?.id && services.data?.filter((s) => s.id === location?.serviceId).length === 1 ? location : undefined
  // Without a service that is surely the row's own, only the addresses the row itself reports are true.
  const ownService = resource && serviceFor(resource.serviceId || offer?.serviceId)
  const platformAccess = ownService ? ownService.platform_access : resource && database(resource).platform_access
  const [deleteOpen, setDeleteOpen] = useState(false)

  const del = useMutation({
    mutationFn: () =>
      apiFetch(`/project/${pid}/cloud/${resourceId}`, { method: "DELETE", cloud: rowLocation }),
    onSuccess: () => {
      toast.success("Database deletion requested")
      setTimeout(invalidate, 1500)
      navigate(listPath)
    },
    onError: (e: Error) => toast.error(e.message),
  })

  const name = resource ? (database(resource).name as string) || resource.externalId || resource.id : ""

  return (
    <>
      <PageHeader
        title={name || "Database"}
        eyebrow="Managed database"
        description={resource ? endpointOf(database(resource)) || "endpoint pending…" : undefined}
        actions={
          <>
            <Button variant="outline" size="sm" onClick={() => navigate(listPath)}>
              <ArrowLeft className="size-4" /> All databases
            </Button>
            <Button
              variant="outline"
              size="sm"
              onClick={() => { void clusters.refetch(); void services.refetch(); void locations.refetch() }}
              disabled={clusters.isFetching || services.isFetching || locations.isFetching}
              aria-label="Refresh"
            >
              <RefreshCw className={clusters.isFetching ? "size-4 animate-spin" : "size-4"} />
            </Button>
          </>
        }
      />

      {clusters.isLoading ? (
        <div className="py-20 text-center text-muted-foreground">Loading…</div>
      ) : !resource ? (
        <EmptyState
          icon={DatabaseZap}
          title="Database not found"
          hint="It may have been deleted, or the link is stale."
          action={
            <Button variant="outline" onClick={() => navigate(listPath)}>
              <ArrowLeft className="size-4" /> Back to databases
            </Button>
          }
        />
      ) : (
        <DatabaseDetail
          key={JSON.stringify([pid, restoreIdentity(resource), rowLocation?.serviceId, rowLocation?.region])}
          pid={pid}
          scope={rowLocation}
          locationLabel={selection && locations.data?.some((l) => l.location && l.serviceId === resource.serviceId)
            ? locationName(selection.current) : resource.region}
          resource={resource}
          engines={enginesFor(rowServiceId(resource))}
          limits={serviceFor(rowServiceId(resource))?.databaseLimits}
          maxNewReplicas={serviceFor(rowServiceId(resource))?.databaseMaxNewReplicas}
          placementNote={serviceFor(rowServiceId(resource))?.databasePlacementNote}
          autoscaleRefusal={serviceFor(rowServiceId(resource))?.databaseAutoscaleRefusal}
          platformVersion={platformVersionFor(rowServiceId(resource))}
          platformAccess={platformAccess}
          locationUnknown={!resource.serviceId && !offer}
          backupService={backupService}
          backupScope={backupScope}
          backupOffered={!!offer}
          paramCatalog={serviceFor(rowServiceId(resource))?.databaseParameters}
          onDeleted={() => setDeleteOpen(true)}
          onPatch={(patch) => patchDatabase(resource.id, patch)}
          onRuntimeChange={(updating) => {
            if (updating) patchDatabase(resource.id, { status: "PROGRESSING" })
            invalidate()
          }}
        />
      )}

      <Dialog open={deleteOpen} onOpenChange={setDeleteOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete database</DialogTitle>
            <DialogDescription>
              {resource && disksStay(String(database(resource).engine))
                ? `You lose “${name}” and all data in it. This cannot be undone. ${disksStay(String(database(resource).engine))}`
                : `Deletes “${name}” and all data stored in it. This cannot be undone.`}{resource && database(resource).engine === "mariadb" && ` ${NO_RESTORE_AFTER_DELETE}`}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleteOpen(false)}>Cancel</Button>
            <Button variant="destructive" onClick={() => del.mutate()} disabled={del.isPending}>
              {del.isPending ? "Deleting…" : "Delete"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}

// ── create form ──────────────────────────────────────────────────────────────
// Radix Select items cannot carry an empty value — this sentinel is the "no storageClass key
// in the create body" pick (the chart then uses the DB cluster's default StorageClass).
const CLUSTER_DEFAULT_STORAGE = "__cluster-default__"

function DatabaseFormDialog({
  engines, limits, storageClasses, maxReplicas, placementNote, platformAccess, restoreSources, checkingRestore, initialRestore, pid, scope, locations, locKey, onLocKey, onClose, onSubmit,
}: {
  engines: Record<string, DatabaseEngineOffer>
  limits?: DatabaseLimits
  storageClasses?: string[]
  platformAccess?: ProjectService["platform_access"]
  maxReplicas?: number // databaseMaxNewReplicas
  // What several instances do not survive at the location (databasePlacementNote).
  placementNote?: string
  // The page supplies only unambiguous sources at the selected location.
  restoreSources: RestoreSource[]
  checkingRestore: boolean
  // Set when the form was opened from a specific backup (detail page → Restore).
  initialRestore?: InitialRestore | null
  // Needed only to list a source's backups when the engine restores by name (mysql).
  pid: string
  scope: CloudScope | undefined
  locations: Location[]
  locKey: string
  onLocKey: (key: string) => void
  onClose: () => void
  onSubmit: (body: Record<string, any>) => Promise<void>
}) {
  const [name, setName] = useState("")
  const selection = useContext(LocationContext)
  // Keep the intent even if the query fails or a refetch drops the row. A later
  // row with the same external id must not silently redirect an existing draft.
  // undefined = not resolved yet (or explicitly starting empty); null =
  // ambiguous or lost source, never auto-pick a later replacement.
  const [picked, setPicked] = useState<RestoreSource | null | undefined>(initialRestore?.snapshot)
  const restoring = !!initialRestore || picked !== undefined
  if (initialRestore && picked === undefined && !checkingRestore) {
    setPicked(restoreSources.find((s) => s.id === initialRestore.sourceId) ?? null)
  }
  const restoreSource = picked && restoreSources.find((s) => sameRestoreSource(s, picked))
  if (picked && !checkingRestore && !restoreSource) setPicked(null)

  // A closed engine takes no new empty database; a restore into a new one goes on.
  const engineKeys = Object.keys(engines).filter((e) => {
    const versions = engines[e]?.versions
    return Array.isArray(versions) && versions.length > 0 && (restoring || !engines[e].closed)
  })
  const [engineSel, setEngineSel] = useState("")
  const engine = restoring ? restoreSource?.engine ?? "" : engineKeys.includes(engineSel) ? engineSel : engineKeys[0] ?? ""
  const offer = engines[engine] ?? {}
  // A restore keeps its source's version, also one that no new database can have.
  const versions = Array.isArray(offer.versions) ? [...offer.versions.filter(Boolean), ...(restoring ? offer.retiredVersions ?? [] : [])] : []
  const [versionSel, setVersionSel] = useState("")
  const preferredVersion = restoring ? restoreSource?.version : versionSel
  const version = preferredVersion && versions.includes(preferredVersion)
    ? preferredVersion
    : offer.default && versions.includes(offer.default) ? offer.default : versions[0] ?? ""
  const offersQueryStatistics = !restoring && engine === "postgresql" && !!offer.queryStatisticsVersions?.includes(version)
  const [queryStatistics, setQueryStatistics] = useState(false)
  // OpenSearch only: deploy Dashboards (own private endpoint). Ignored for other engines.
  const [dashboards, setDashboards] = useState(false)
  // Restore-from-backup. A recovered database is a NEW one: these engines take physical
  // backups, which can only be laid on a fresh data directory, so the damaged database stays
  // untouched until the customer is satisfied with the replacement.
  const [restoreTime, setRestoreTime] = useState("")
  const restoreCandidates = restoreSources.filter((c) => c.engine === engine)
  // mysql restores by NAMING a backup object and mariadb one file; the other engines find their own base backup.
  const needsBackupPick = !!restoreSource && (engine === "mysql" || engine === "mariadb")
  const [restoreBackup, setRestoreBackup] = useState(initialRestore?.backupName ?? "")
  const sourceBackups = useQuery({
    queryKey: ["restore-backups", pid, restoreSource],
    enabled: needsBackupPick && !checkingRestore, retry: false, gcTime: 0, staleTime: 0,
    queryFn: async () => {
      if (!restoreSource) throw new Error("No restore source")
      return completedBackups(pid, restoreSource)
    },
  })
  const backupChoices = sourceBackups.data ?? []
  const chosenBackup = backupChoices.find((b) => b.name === restoreBackup)
  const namedBackupOK = sourceBackups.isSuccess && !sourceBackups.isFetching && !!chosenBackup
  // A backup of one MariaDB instance starts one instance only, and the API refuses more. Until a file is chosen the row
  // says it of the newest one.
  const restoreLimit = restoreSource ? (chosenBackup ? chosenBackup.restoreMaxReplicas : restoreSource.maxReplicas) : undefined
  const restoringFile = !!restoreSource && engine === "mariadb"
  const fitting = offeredReplicas(offer, maxReplicas, restoreLimit)
  // None fits: the API says why, and for a MariaDB backup the form does.
  const allowedReplicas = fitting.length || restoringFile ? fitting : offeredReplicas(offer)
  const [replicasSel, setReplicasSel] = useState("")
  const replicas = allowedReplicas.includes(Number(replicasSel)) ? Number(replicasSel) : allowedReplicas[0]
  const note = instancesNote(engine, allowedReplicas.some((n) => n > 1))
  // Dashboards OIDC, offered up front so SSO does not need a second trip through the actions
  // menu. Same fields (and same server-side rule) as the post-create SSO dialog.
  const [ssoConnectUrl, setSsoConnectUrl] = useState("")
  const [ssoClientId, setSsoClientId] = useState("")
  const [ssoRedirect, setSsoRedirect] = useState("")

  const [preset, setPreset] = useState<string>("S")
  const [cpu, setCpu] = useState(String(SIZE_PRESETS[0].cpu))
  const [memory, setMemory] = useState(String(SIZE_PRESETS[0].memoryGiB))
  const [storage, setStorage] = useState("20")
  const [storageClass, setStorageClass] = useState("") // "" = cluster default (no key sent)
  const [allowedCidrs, setAllowedCidrs] = useState("")
  const [pending, setPending] = useState(false)
  const activeRead = useRef<symbol | null>(null)
  const [interrupted, setInterrupted] = useState(false)

  const pickPreset = (key: string) => {
    setPreset(key)
    const p = SIZE_PRESETS.find((x) => x.key === key)
    if (p) {
      setCpu(String(p.cpu))
      setMemory(String(p.memoryGiB))
    }
  }

  // Provider size limits (service DTO databaseLimits) — 0/absent means unbounded.
  const maxCpu = limits?.maxCpu || 0
  const maxMemory = limits?.maxMemoryGiB || 0
  const maxStorage = limits?.maxStorageGiB || 0
  const cpuOk = Number(cpu) >= 1 && (!maxCpu || Number(cpu) <= maxCpu)
  const memoryOk = Number(memory) >= 1 && (!maxMemory || Number(memory) <= maxMemory)
  const storageOk = Number(storage) >= 1 && (!maxStorage || Number(storage) <= maxStorage)
  const restoreOk = !restoring || (!checkingRestore && !!restoreSource && !!scope &&
    scope.serviceId === restoreSource.location.serviceId && scope.region === restoreSource.location.region &&
    version === restoreSource.version && !!replicas && (!needsBackupPick || (namedBackupOK && chosenBackup.restorable !== false)))
  const valid = !!scope && !!name.trim() && !!engine && !!version && cpuOk && memoryOk && storageOk && restoreOk
  // A closed or invalidated form cannot dispatch after its reads finish.
  useLayoutEffect(() => () => { activeRead.current = null }, [picked, checkingRestore])

  const submit = async () => {
    if (!valid || pending) return
    setInterrupted(false)
    setPending(true)
    try {
      if (restoreSource) {
        const read = Symbol()
        activeRead.current = read
        const fresh = await confirmRestoreSource(pid, restoreSource)
        if (activeRead.current !== read) return setInterrupted(true)
        if (!fresh) {
          setPicked(null)
          return
        }
        if (needsBackupPick) {
          const answer = await sourceBackups.refetch({ throwOnError: true })
          if (activeRead.current !== read) return setInterrupted(true)
          const file = answer.data?.find((b) => b.name === restoreBackup)
          if (!file || file.restorable === false) throw new Error("Backup no longer available")
          // The form shows the new limit by now. The customer decides whether the smaller database will do.
          if (!offeredReplicas(offer, file.restoreMaxReplicas).includes(replicas)) {
            throw new Error(`This backup can be restored into ${file.restoreMaxReplicas} instance only by now. Nothing was created. Look at the number of replicas, then try again.`)
          }
        }
      }
      await onSubmit({
        name: name.trim(),
        engine,
        version,
        replicas,
        cpu: Number(cpu),
        memoryGiB: Number(memory),
        storageGiB: Number(storage),
        ...(storageClass ? { storageClass } : {}),
        ...(allowedCidrs.trim()
          ? { allowedCidrs: allowedCidrs.split(",").map((c) => c.trim()).filter(Boolean) }
          : {}),
        // The server refuses a beta engine without the explicit acknowledgement.
        ...(offer.beta ? { beta: true } : {}),
        ...(offersQueryStatistics && queryStatistics ? { queryStatistics: true } : {}),
        ...(restoreSource
          ? {
              restoreFrom: {
                sourceDatabaseId: restoreSource.id,
                ...(restoreTime ? { targetTime: new Date(restoreTime).toISOString() } : {}),
                ...(restoreBackup ? { backupName: restoreBackup } : {}),
              },
            }
          : {}),
        ...(engine === "opensearch" && dashboards ? { dashboards: true } : {}),
        ...(engine === "opensearch" && dashboards && ssoConnectUrl.trim() && ssoClientId.trim()
          ? {
              sso: {
                connectUrl: ssoConnectUrl.trim(),
                clientId: ssoClientId.trim(),
                ...(ssoRedirect.trim() ? { baseRedirectUrl: ssoRedirect.trim() } : {}),
              },
            }
          : {}),
      })
    } catch (e) {
      toast.error((e as Error).message)
    } finally {
      setPending(false)
    }
  }

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()} hasDraft={!!engineSel || preset !== "S" || !!initialRestore || queryStatistics}>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-xl">
        <DialogHeader>
          <DialogTitle>Create database</DialogTitle>
          <DialogDescription>
            The database is provisioned and operated by the platform and reachable over a
            private endpoint.
          </DialogDescription>
        </DialogHeader>
        <fieldset className="grid min-w-0 gap-4 py-2" disabled={pending}>
          {restoring && checkingRestore ? (
            <p role="status" className="text-sm text-muted-foreground">Checking restore source…</p>
          ) : restoring && !restoreSource ? (
            <p role="alert" className="text-sm text-destructive">
              Restore unavailable. Close this form and check the source database, location and engine version before trying again.
            </p>
          ) : restoreSource && interrupted ? (
            <p role="alert" className="text-sm text-destructive">Database information refreshed. Review the source and try again. No create request was sent.</p>
          ) : null}
          {!restoring && !locKey && <p role="alert">This provider is no longer available. Close the form and try again.</p>}
          {locations.length > 1 && (
            <div className="grid gap-2">
              <Label htmlFor="db-location">{selection ? "Provider" : "Location"}</Label>
              <Select
                value={locKey}
                disabled={restoring}
                onValueChange={(k) => {
                  if (restoring || k === locKey) return
                  onLocKey(k)
                  // Offered engines/versions/storage classes can differ per location — clear
                  // stale picks.
                  setEngineSel("")
                  setVersionSel("")
                  setStorageClass("")
                  setQueryStatistics(false)
                }}
              >
                <SelectTrigger id="db-location">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {locations.map((l) => (
                    <SelectItem key={locKeyOf(l)} value={locKeyOf(l)}>
                      {l.displayName || l.region}
                      {l.serviceName || selection ? ` — ${l.serviceName || l.serviceId}` : ""}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          )}

          <div className="grid gap-2">
            <Label htmlFor="db-name">Name</Label>
            <Input id="db-name" value={name} onChange={(e) => setName(e.target.value)} placeholder="orders-db" />
          </div>

          <div className="grid gap-2">
            <Label>Engine</Label>
            {engineKeys.length === 0 ? (
              <p className="text-sm text-muted-foreground">No engines offered at this location.</p>
            ) : (
              <div className="grid grid-cols-2 gap-2 sm:grid-cols-3">
                {engineKeys.map((e) => (
                  <button
                    key={e}
                    type="button"
                    disabled={restoring}
                    aria-pressed={e === engine}
                    className={`rounded-lg border p-3 text-left text-sm transition-colors disabled:cursor-not-allowed ${
                      e === engine ? "border-primary bg-primary/5" : "hover:bg-muted/50"
                    }`}
                    onClick={() => {
                      setEngineSel(e)
                      setVersionSel("")
                      setQueryStatistics(false)
                    }}
                  >
                    <span className="flex items-center gap-1.5 font-medium">
                      {engineLabel(e)}
                      {engines[e]?.beta ? <Badge variant="outline">Beta</Badge> : null}
                    </span>
                    {ENGINES[e]?.hint ? (
                      <span className="text-xs text-muted-foreground">{ENGINES[e].hint}</span>
                    ) : null}
                  </button>
                ))}
              </div>
            )}
            {offer.beta ? (
              <p className="text-xs text-muted-foreground">
                {engineLabel(engine)} is offered in beta — not covered by the platform SLA yet.
              </p>
            ) : null}
            {ENGINE_WARNING[engine] ? <p role="note" className="text-sm text-warning-text">{ENGINE_WARNING[engine]}</p> : null}
          </div>

          {supports(engine, "RESTORE") && restoreCandidates.length > 0 && (
            <div className="grid gap-2 border p-3">
              <Label htmlFor="db-restore">Restore from a backup{initialRestore ? "" : " (optional)"}</Label>
              <p className="text-xs text-muted-foreground">
                Recovers another {engineLabel(engine)} database into this new one. The source is
                left running and untouched.
              </p>
              <Select
                value={restoreSource?.id ?? "none"}
                disabled={!!initialRestore || checkingRestore || pending}
                onValueChange={(v) => {
                  if (initialRestore) return
                  const source = restoreCandidates.find((c) => c.id === v)
                  if (!source && v !== "none") return
                  if (source) onLocKey(locKey)
                  setInterrupted(false)
                  setPicked(source)
                  setRestoreBackup("")
                  setRestoreTime("")
                  setQueryStatistics(false)
                }}
              >
                <SelectTrigger id="db-restore"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {!initialRestore && <SelectItem value="none">Start empty</SelectItem>}
                  {restoreCandidates.map((c) => (
                    <SelectItem key={c.id} value={c.id}>{c.name}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
              {needsBackupPick && initialRestore?.backupName && (
                <p className="text-xs text-muted-foreground">Backup to restore: {initialRestore.backupName}</p>
              )}
              {restoreSource && needsBackupPick && !initialRestore?.backupName ? (
                <div className="grid gap-1">
                  <Label className="text-xs" htmlFor="db-backup">Backup to restore</Label>
                  <Select value={restoreBackup} onValueChange={setRestoreBackup} disabled={!sourceBackups.isSuccess || sourceBackups.isFetching || pending}>
                    <SelectTrigger id="db-backup">
                      <SelectValue placeholder={sourceBackups.isPending ? "Loading…" : "Pick a backup"} />
                    </SelectTrigger>
                    <SelectContent>
                      {backupChoices.map((b) => (
                        <SelectItem key={b.name} value={b.name}>
                          {b.name} {b.finishedAt ? `· ${timeAgo(b.finishedAt)}` : ""}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  {backupChoices.length === 0 && sourceBackups.isSuccess ? (
                    <p className="text-xs text-muted-foreground">
                      This database has no completed backups yet.
                    </p>
                  ) : null}
                </div>
              ) : null}
              {needsBackupPick && (sourceBackups.isError || (initialRestore?.backupName && sourceBackups.isSuccess && !namedBackupOK && !sourceBackups.isFetching)) && (
                <div className="flex flex-wrap items-center gap-3">
                  <p role="alert" className="text-sm text-destructive">{sourceBackups.error instanceof ApiError && sourceBackups.error.status === 503
                    ? "The backups cannot be read at the moment. That does not mean that they are gone."
                    : "Could not confirm a completed backup for this database."}</p>
                  {sourceBackups.isError && <Button type="button" size="sm" variant="outline" onClick={() => void sourceBackups.refetch()}>Try again</Button>}
                </div>
              )}
              {chosenBackup?.restorable === false ? (
                <p role="alert" className="text-sm text-destructive">
                  This backup cannot be restored at this location any more. Its data is still in the database: make a dump, or ask your operator.
                </p>
              ) : null}
              {restoringFile ? (
                <p role="note" className="text-xs text-muted-foreground">
                  Changes made after the backup are not included. The other database users of the source come along with the passwords
                  they had then, also users that were removed since. Only <code>app</code> gets a new password.
                </p>
              ) : null}
              {restoreSource && !needsBackupPick ? (
                <div className="grid gap-1">
                  <Label htmlFor="rs-time" className="text-xs">Recover to (optional)</Label>
                  <Input id="rs-time" type="datetime-local" value={restoreTime} onChange={(e) => setRestoreTime(e.target.value)} />
                  <p className="text-xs text-muted-foreground">
                    Leave empty to recover everything the archive holds — the backup plus every change made after it. Set a
                    time only to deliberately go back to that instant.
                  </p>
                </div>
              ) : null}
            </div>
          )}

          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <div className="grid gap-2">
              <Label htmlFor="db-version">Version</Label>
              <Select value={version} onValueChange={(v) => { setVersionSel(v); setQueryStatistics(false) }} disabled={restoring}>
                <SelectTrigger id="db-version">
                  <SelectValue placeholder={versions.length ? "Pick a version" : "No versions offered"} />
                </SelectTrigger>
                <SelectContent>
                  {versions.map((v) => (
                    <SelectItem key={v} value={v}>{v}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="grid gap-2">
              <Label htmlFor="db-replicas">Replicas</Label>
              <Select value={String(replicas ?? "")} onValueChange={setReplicasSel}>
                <SelectTrigger id="db-replicas">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {allowedReplicas.map((n) => (
                    <SelectItem key={n} value={String(n)}>
                      {replicaLabel(engine, n)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          </div>
          {restoringFile && (restoreLimit || !replicas) ? (
            <p role="note" className="text-xs text-muted-foreground" data-testid="db-restore-limit">
              {restoreLimit ? <>
                {chosenBackup ? "This" : "The newest"} backup can be restored into {restoreLimit} instance only: the database had one when
                it was taken, or it is not known that it had more.{" "}
              </> : null}
              {!replicas ? "This location cannot make such a database now, so the backup cannot be restored here. Ask your operator."
                : !offer.closed && offeredReplicas(offer, maxReplicas).length > allowedReplicas.length
                  ? "For more instances create an empty database and copy the data into it with a dump." : null}
            </p>
          ) : null}
          {replicas > 1 && placementNote ? <p role="note" className="text-xs text-muted-foreground">{placementNote}</p> : null}
          {replicas === 1 ? (
            <p className="text-xs text-muted-foreground" data-testid="db-one-replica">
              With 1 replica the database is away while it restarts, when its platform machine stops, and when a platform upgrade
              replaces that machine (75 seconds and about 4 minutes in two tests).{" "}
              <Link to="/docs/guides/high-availability" target="_blank" rel="noopener noreferrer" className="underline underline-offset-4">What stops when</Link>
            </p>
          ) : null}
          {note && (allowedReplicas.length > 1 || replicas === 1) ? (
            <p className="text-xs text-muted-foreground" data-testid="db-instances-note">{note}</p>
          ) : null}

          {offersQueryStatistics && (
            <div className="flex items-center justify-between gap-3 border p-3">
              <div>
                <Label htmlFor="db-query-statistics">PostgreSQL query statistics</Label>
                <p id="db-query-statistics-help" className="text-xs text-muted-foreground">
                  Track normalized statements with pg_stat_statements across this cluster. Privileged database roles can see other users’
                  query text. This choice cannot be changed after creation, and physical restores inherit it.
                </p>
              </div>
              <Switch id="db-query-statistics" aria-describedby="db-query-statistics-help" checked={queryStatistics} onCheckedChange={setQueryStatistics} />
            </div>
          )}

          {engine === "opensearch" ? (
            <div className="flex items-center justify-between border p-3">
              <div>
                <Label htmlFor="db-dashboards" className="text-sm font-medium">OpenSearch Dashboards</Label>
                <div className="text-xs text-muted-foreground">
                  Deploys Dashboards with its own private endpoint.
                </div>
              </div>
              <Switch id="db-dashboards" checked={dashboards} onCheckedChange={setDashboards} />
            </div>
          ) : null}

          {engine === "opensearch" && dashboards ? (
            <div className="grid gap-3 border p-3">
              <div className="text-sm font-medium">Dashboards single sign-on (optional)</div>
              <div className="grid gap-2">
                <Label htmlFor="db-sso-connect">OIDC discovery URL</Label>
                <Input id="db-sso-connect" value={ssoConnectUrl} onChange={(e) => setSsoConnectUrl(e.target.value)} placeholder="https://idp.example.com/realms/main/.well-known/openid-configuration" />
              </div>
              <div className="grid gap-2">
                <Label htmlFor="db-sso-client">Client ID</Label>
                <Input id="db-sso-client" value={ssoClientId} onChange={(e) => setSsoClientId(e.target.value)} placeholder="opensearch-dashboards" />
              </div>
              <div className="grid gap-2">
                <Label htmlFor="db-sso-redirect">Base redirect URL</Label>
                <Input id="db-sso-redirect" value={ssoRedirect} onChange={(e) => setSsoRedirect(e.target.value)} placeholder="https://dashboards.example.com" />
              </div>
              <p className="text-xs text-muted-foreground">
                Register a PUBLIC OIDC client (PKCE) — no client secret is stored. Leave blank to
                configure SSO later.
              </p>
            </div>
          ) : null}

          <div className="grid gap-2">
            <Label>Size</Label>
            <div className="grid grid-cols-4 gap-2">
              {SIZE_PRESETS.map((p) => (
                <Button
                  key={p.key}
                  type="button"
                  variant={preset === p.key ? "default" : "outline"}
                  onClick={() => pickPreset(p.key)}
                >
                  {p.label}
                  <span className="text-xs opacity-70">{p.cpu}c/{p.memoryGiB}G</span>
                </Button>
              ))}
              <Button
                type="button"
                variant={preset === "custom" ? "default" : "outline"}
                onClick={() => setPreset("custom")}
              >
                Custom
              </Button>
            </div>
            {preset === "custom" && (
              <div className="grid grid-cols-2 gap-3">
                <div className="grid gap-2">
                  <Label htmlFor="db-cpu">vCPU</Label>
                  <Input id="db-cpu" type="number" min={1} max={maxCpu || undefined} value={cpu} onChange={(e) => setCpu(e.target.value)} />
                </div>
                <div className="grid gap-2">
                  <Label htmlFor="db-mem">Memory (GiB)</Label>
                  <Input id="db-mem" type="number" min={1} max={maxMemory || undefined} value={memory} onChange={(e) => setMemory(e.target.value)} />
                </div>
              </div>
            )}
            {maxCpu > 0 && Number(cpu) > maxCpu ? (
              <p className="text-xs text-destructive">At most {maxCpu} vCPU per database at this location.</p>
            ) : null}
            {maxMemory > 0 && Number(memory) > maxMemory ? (
              <p className="text-xs text-destructive">At most {maxMemory} GiB memory per database at this location.</p>
            ) : null}
          </div>

          <div className="grid gap-2">
            <Label htmlFor="db-storage">Storage (GiB)</Label>
            <Input id="db-storage" type="number" min={1} max={maxStorage || undefined} value={storage} onChange={(e) => setStorage(e.target.value)} />
            {maxStorage > 0 && Number(storage) > maxStorage ? (
              <p className="text-xs text-destructive">At most {maxStorage} GiB storage per database at this location.</p>
            ) : null}
            <p className="text-xs text-muted-foreground">Storage can be grown later, never shrunk.</p>
            {backupCeiling(offer) && <p role="note" className="text-xs text-muted-foreground">{backupCeiling(offer)}</p>}
          </div>

          {(storageClasses?.length ?? 0) > 0 && (
            <div className="grid gap-2">
              <Label htmlFor="db-storageclass">Storage class</Label>
              <Select
                value={storageClass || CLUSTER_DEFAULT_STORAGE}
                onValueChange={(v) => setStorageClass(v === CLUSTER_DEFAULT_STORAGE ? "" : v)}
              >
                <SelectTrigger id="db-storageclass">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={CLUSTER_DEFAULT_STORAGE}>Cluster default</SelectItem>
                  {(storageClasses ?? []).map((sc) => (
                    <SelectItem key={sc} value={sc}>{sc}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <p className="text-xs text-muted-foreground">
                The storage tier the database volume is provisioned on — it cannot be changed later.
              </p>
            </div>
          )}

          <div className="grid gap-2">
            <Label htmlFor="db-cidrs">Allowed CIDRs (optional, comma-separated)</Label>
            <Input
              id="db-cidrs"
              className="font-mono"
              value={allowedCidrs}
              onChange={(e) => setAllowedCidrs(e.target.value)}
              placeholder="192.0.2.0/24, 198.51.100.7/32"
            />
            <MaintenanceAccess access={platformAccess} />
            <p className="text-xs text-muted-foreground">
              {ALLOWED_CIDRS_HELP}
            </p>
          </div>
        </fieldset>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button onClick={() => void submit()} disabled={!valid || pending}>
            {pending ? "Working…" : "Create database"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// ── detail body (the manage surface, rendered by the detail page) ─────────────
type ConnectionInfo = {
  host?: string
  port?: number
  dbname?: string
  username?: string
  password?: string
  uri?: string
  engine?: string
}

function DatabaseDetail({
  pid, scope, locationLabel, resource, engines, limits, maxNewReplicas, placementNote, autoscaleRefusal, platformVersion, platformAccess, locationUnknown, backupService, backupScope, backupOffered, paramCatalog, onDeleted, onPatch, onRuntimeChange,
}: {
  pid: string
  locationLabel?: string
  scope: CloudScope | undefined
  resource: CloudResource
  engines: Record<string, DatabaseEngineOffer>
  limits?: DatabaseLimits
  maxNewReplicas?: number // databaseMaxNewReplicas
  placementNote?: string
  autoscaleRefusal?: string
  platformVersion: string
  // The maintenance addresses that a save would add. The row's own platform_access is what applies today: empty while
  // the database is open to all.
  platformAccess?: ProjectService["platform_access"]
  // An old row that no single location fits. A save would add the maintenance addresses of a guessed one.
  locationUnknown: boolean
  backupService?: ProjectService
  backupScope?: CloudScope
  backupOffered: boolean
  // Per-engine tunable catalog from the service DTO — the configuration form renders from
  // this, so it can never offer a setting the server allowlist would reject.
  paramCatalog?: Record<string, unknown[]>
  onDeleted: () => void
  onRuntimeChange: (updating: boolean) => void
  // Optimistically applies a partial data.database patch to the cached row — called after
  // every successful mutating action so the sheet reflects the request immediately.
  onPatch: (patch: Record<string, any>) => void
}) {
  const d = database(resource)
  const name = (d.name as string) || resource.externalId || resource.id
  const engine = String(d.engine ?? "")
  const endpoint = endpointOf(d)
  const busy = !dbSettled(d)
  const offer = engines[engine]
  const allowedReplicas = offer?.replicas?.length ? offer.replicas : [1, 3]
  // Whether the create form of this location can make a database of this engine with several instances.
  const newWithSeveral = Array.isArray(offer?.versions) && offer.versions.length > 0 && !offer.closed
    && allowedReplicas.some((n) => n > 1 && (!maxNewReplicas || n <= maxNewReplicas))
  const replicas = Number(d.replicas ?? 1)
  const severalOffered = allowedReplicas.some((n) => n > 1)
  const oneInstance = replicas === 1 ? ONE_INSTANCE[engine] : undefined
  const neverRestarts = replicas === 1 && engine === "opensearch" // it takes no setting (ONE_INSTANCE)
  const ready = fewerReady(d)
  const growing = replicas > 1 && ready != null
  const stuck = (d.stuck_instances as StuckInstance[] | undefined) ?? []
  const diskFull = d.disk_full === true
  const disk = d.disk as DiskUse | undefined

  const [resizeOpen, setResizeOpen] = useState(false)
  const [storageOpen, setStorageOpen] = useState(false)
  const [upgradeOpen, setUpgradeOpen] = useState(false)
  const [imageOpen, setImageOpen] = useState(false)
  const [replicasOpen, setReplicasOpen] = useState(false)
  const [restartOpen, setRestartOpen] = useState(false)
  const [rebuilding, setRebuilding] = useState<string | null>(null)
  const [resetOpen, setResetOpen] = useState(false)
  const [cidrsOpen, setCidrsOpen] = useState(false)
  const [ssoOpen, setSsoOpen] = useState(false)
  const [domainOpen, setDomainOpen] = useState(false)
  const [autoscaleOpen, setAutoscaleOpen] = useState(false)
  const autoscaleOn = Number(d.autoscale_enabled) === 1
  const [accessOpen, setAccessOpen] = useState(false)
  const removing = (d.removing_users as { name: string; message?: string }[] | undefined) ?? []
  const extensionKey = JSON.stringify([pid, resource.id, resource.externalId, resource.serviceId, resource.region, d.created_at])
  // As for backups, never borrow an offer from the first location for an ambiguous legacy row.
  const manage = !!backupScope && backupService?.status !== "DISABLED" && backupService?.provider === "dbaas"
  const choices = runtimeChoices(d, manage ? backupService.databaseEngines?.[engine] : undefined)
  const extensionTab = engine === "postgresql" ? "Extensions" : engine === "mariadb" && (choices.length || d.mariadb_plugins) ? "Plugins" : null
  const backupConfigured = backupService?.databaseBackupConfigured === true
  const [paramsOpen, setParamsOpen] = useState(false)
  const backupsOn = d.backup?.enabled === true
  const readEndpointOn = d.read_endpoint === true
  const [readOpen, setReadOpen] = useState(false)
  // The tunable catalog comes from the SERVER so the form can never offer a setting the
  // allowlist would reject.
  const paramDefs = (paramCatalog?.[engine] ?? []) as ParamDef[]
  const [policiesOpen, setPoliciesOpen] = useState(false)
  // MANAGE_ACCESS returns a password per NEWLY declared user, exactly once.
  const [newCredentials, setNewCredentials] = useState<Record<string, string> | null>(null)
  // RESET_PASSWORD's result is shown exactly once and never stored anywhere else.
  const [newPassword, setNewPassword] = useState<string | null>(null)

  const act = (action: string, data?: Record<string, any>) =>
    apiFetch<{ result?: any }>(`/project/${pid}/cloud/${resource.id}/action`, {
      method: "POST",
      body: { action, data: data ?? {} },
      cloud: scope,
    })

  const retryIndexes = useMutation({
    mutationFn: () => act("RETRY_INDEX_REBUILD"),
    onSuccess: () => toast.success("Index rebuild requested"),
    onError: (e: Error) => toast.error(e.message),
  })
  const missing = (d.missing_indexes ?? []) as MissingIndex[]
  const leaveOut = useMutation({
    mutationFn: ({ database, name }: IndexName) => act("LEAVE_INDEX_OUT", { database, name }),
    onSuccess: (_, left) => onPatch({ missing_indexes: missing.filter((i) => i.database !== left.database || i.name !== left.name) }),
    onError: (e: Error) => toast.error(e.message),
  })
  const definitions = useMutation({
    mutationFn: async () => (await act("GET_INDEX_DEFINITIONS")).result as (IndexName & { definition: string })[],
    onError: (e: Error) => toast.error(e.message),
  })

  // Connection info is fetched on demand and kept only in this mutation's local state —
  // it carries the live password and must never land in the query cache.
  const conn = useMutation({
    mutationFn: () => act("GET_CONNECTION_INFO"),
    onError: (e: Error) => toast.error(e.message),
  })
  const connInfo = (conn.data?.result ?? null) as ConnectionInfo | null

  const restart = useMutation({
    mutationFn: () => act("RESTART"),
    onSuccess: () => {
      onPatch({ status: "PROGRESSING" })
      toast.success("Restart started")
      setRestartOpen(false)
    },
    onError: (e: Error) => toast.error(e.message),
  })

  const rebuild = useMutation({
    mutationFn: (instance: string) => act("REBUILD_INSTANCE", { instance }),
    onSuccess: (_, instance) => {
      onPatch({ status: "PROGRESSING", stuck_instances: stuck.filter((i) => i.name !== instance) })
      toast.success("Rebuild started")
      setRebuilding(null)
    },
    onError: (e: Error) => toast.error(e.message),
  })

  const resetPassword = useMutation({
    mutationFn: () => act("RESET_PASSWORD"),
    onSuccess: (res) => {
      const pw = res?.result?.password as string | undefined
      setResetOpen(false)
      if (!pw) {
        toast.error("The new password was not returned — try again")
        return
      }
      conn.reset() // any previously fetched connection info now shows a stale password
      setNewPassword(pw)
    },
    onError: (e: Error) => toast.error(e.message),
  })

  return (
    <>
      <div className="space-y-6">
        <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
          <div className="border bg-card p-3">
            <div className="text-xs text-muted-foreground">Status</div>
            <div className="mt-1">
              <StatusBadge status={(d.status as string) || undefined} />
            </div>
          </div>
          <div className="border bg-card p-3">
            <div className="text-xs text-muted-foreground">Engine</div>
            <div className="text-sm">
              {engineLabel(engine)} <span className="text-muted-foreground">{String(d.version ?? "")}</span>
            </div>
          </div>
          <div className="border bg-card p-3">
            <div className="text-xs text-muted-foreground">Size</div>
            <div className="text-sm">{sizeOf(d) || "\u2014"}</div>
          </div>
          <div className="border bg-card p-3">
            <div className="text-xs text-muted-foreground">Sync</div>
            <div className="text-sm">{(d.sync_status as string) || "\u2014"}</div>
          </div>
        </div>

        {typeof d.status_message === "string" && d.status_message !== "" && (
          <div className="flex flex-wrap items-center justify-between gap-3 border border-warning/40 bg-warning/10 p-3 text-sm" role="status">
            <p className="min-w-0 flex-1 basis-64">{d.status_message}</p>
            {diskFull && <Button size="sm" variant="outline" onClick={() => setStorageOpen(true)}>Grow storage</Button>}
          </div>
        )}

        {d.storage_shortfall?.message && (
          <p className="border border-warning/40 bg-warning/10 p-3 text-sm" role="status">{d.storage_shortfall.message}</p>
        )}

        {/* disk_full is the later state, in which the database has stopped: its own message is above. */}
        {!diskFull && disk?.message && (
          <div className="flex flex-wrap items-center justify-between gap-3 border border-warning/40 bg-warning/10 p-3 text-sm" role="status">
            <p className="min-w-0 flex-1 basis-64">{disk.message}</p>
            <Button size="sm" variant="outline" onClick={() => setStorageOpen(true)}>Grow storage</Button>
          </div>
        )}

        {d.system_image_error && <p role="alert" className="break-words border border-warning/40 bg-warning/10 p-3 text-sm">{d.system_image_error}</p>}
        {missing.length > 0 && (
          <div className="space-y-2 border border-warning/40 bg-warning/10 p-3 text-sm" role="status">
            {missing.map(({ database, name, reason, ended }) => {
              const sql = definitions.data?.find((i) => i.database === database && i.name === name)?.definition
              return (
                <div key={JSON.stringify([database, name])} className="space-y-1 break-words">
                  <p>Index {database}.{name} {ended ? "was not rebuilt" : "is missing"}: {reason}</p>
                  {sql && <pre className="overflow-auto whitespace-pre-wrap break-all text-xs">{sql}</pre>}
                  <div className="flex flex-wrap gap-2">
                    {sql && <Button size="sm" variant="outline" onClick={() => void copyText(sql)}>Copy definition</Button>}
                    {d.can_leave_index_out === true && (
                      <Button size="sm" variant="outline" aria-label={`Leave out ${database}.${name}`} onClick={() => leaveOut.mutate({ database, name })} disabled={leaveOut.isPending}>Leave it out</Button>
                    )}
                  </div>
                </div>
              )
            })}
            {missing.some((i) => !i.ended) && <p>ProxCloud tries again by itself. You can close this page.</p>}
            {d.can_leave_index_out === true && <p>Copy the definition before you leave an index out. ProxCloud will no longer show it.</p>}
            <div className="flex flex-wrap gap-2">
              <Button size="sm" variant="outline" onClick={() => definitions.mutate()} disabled={definitions.isPending}>Show definitions</Button>
              {missing.some((i) => !i.ended) && <Button size="sm" onClick={() => retryIndexes.mutate()} disabled={retryIndexes.isPending}>Create again</Button>}
            </div>
          </div>
        )}

        {stuck.map((i) => (
          <div key={i.name} className="flex flex-wrap items-center justify-between gap-3 border border-warning/40 bg-warning/10 p-3 text-sm" role="status">
            <p className="min-w-0 flex-1 basis-64">
              Instance <span className="font-mono text-xs">{i.name}</span> has not followed the primary since {fmtDateTime(i.since)}. {i.reason}
            </p>
            {i.rebuild && (
              <Button size="sm" variant="outline" aria-label={`Rebuild ${i.name}`} onClick={() => setRebuilding(i.name)}>Rebuild</Button>
            )}
          </div>
        ))}

        {ENGINE_WARNING[engine] && (
          <p role="note" className="border border-warning/40 bg-warning/10 p-3 text-sm">{ENGINE_WARNING[engine]}</p>
        )}

        {busy && !diskFull && (
          <div className="flex items-center gap-2 border bg-card p-4">
            <Loader2 className="size-4 animate-spin text-muted-foreground" />
            <span className="text-sm">
              Working on it {"\u2014"} this page refreshes itself. The endpoint appears once the
              load balancer is programmed (a few minutes on first create).
            </span>
          </div>
        )}

        {connInfo && <ConnectionInfoCard info={connInfo} onClose={() => conn.reset()} />}

        {/* One tab per concern, each carrying BOTH the current state and the controls that
            change it. The flat button row this replaces made every action look equally likely
            and told the customer nothing about what was already configured. */}
        <Tabs defaultValue="overview">
          <div className="-mx-1 overflow-x-auto px-1 pb-1">
            <TabsList className="w-max">
              <TabsTrigger value="overview">Overview</TabsTrigger>
              <TabsTrigger value="connect">Connection</TabsTrigger>
              {supports(engine, "MANAGE_ACCESS") && (
                <TabsTrigger value="access">{accessLabel(engine)}</TabsTrigger>
              )}
              {extensionTab && <TabsTrigger value="extensions">{extensionTab}</TabsTrigger>}
              {supports(engine, "BACKUP") && backupConfigured && <TabsTrigger value="backups">Backups</TabsTrigger>}
              {paramDefs.length > 0 && <TabsTrigger value="config">Configuration</TabsTrigger>}
              <TabsTrigger value="logs">Logs</TabsTrigger>
            </TabsList>
          </div>

          <TabsContent value="overview" className="mt-4 space-y-4">
            <Card>
              <CardHeader><CardTitle className="text-base">Details</CardTitle></CardHeader>
              <CardContent>
                {typeof d.notice === "string" && d.notice && (
                  <div className="mb-4 flex flex-wrap items-center gap-3">
                    <p role="note" className="text-sm text-warning-text">{d.notice}</p>
                    {d.system_image_update === true && (
                      <Button size="sm" variant="outline" onClick={() => setImageOpen(true)}>Update system image</Button>
                    )}
                  </div>
                )}
                <dl className="grid gap-x-8 gap-y-3 text-sm sm:grid-cols-2">
                  <DbRow k="Instances" v={ready != null ? `${ready} of ${replicas} ready` : String(replicas)} />
                  <DbRow k="Compute" v={computeOf(d) || "\u2014"} />
                  <DbRow k="Storage" v={diskOf(d) || "\u2014"} />
                  {disk && <DbRow k="Disk in use" v={diskUseText(disk, replicas)} />}
                  <DbRow k="Storage class" v={(d.storage_class as string) || "cluster default"} mono />
                  <DbRow k="Location" v={locationLabel || "\u2014"} />
                  <DbRow k="Platform" v={`${(d.chart_version as string) || "\u2014"}${platformVersion && platformVersion !== d.chart_version ? ` (pin ${platformVersion})` : ""}`} mono />
                  {d.last_backup && <DbRow k="Last good backup" v={<LastGoodBackup db={d} />} />}
                  {engine === "mariadb" && d.restored_from?.backup_at && (
                    <DbRow k="Made from a backup of" v={`${d.restored_from.id}, ${fmtDateTime(d.restored_from.backup_at)}`} />
                  )}
                </dl>
              </CardContent>
            </Card>

            <Card>
              <CardHeader><CardTitle className="text-base">Size and lifecycle</CardTitle></CardHeader>
              <CardContent className="flex flex-wrap gap-2">
                {(growing ? ready === 1 : replicas === 1 && (severalOffered || oneInstance)) ? (
                  <p className="basis-full text-sm text-muted-foreground" data-testid="db-single-instance">
                    This database has one instance{growing ? " that is ready" : ""}: it is away while it restarts, and while the machine that runs it does.{" "}
                    {growing ? "This ends when the others are ready."
                      : instancesNote(engine, severalOffered) ? instancesNote(engine, severalOffered)
                      : supports(engine, "SCALE_REPLICAS") ? "For a database you depend on we recommend several instances (Scale replicas)."
                        : newWithSeveral ? `For a database you depend on we recommend several instances: create a new ${engineLabel(engine)} database with more and copy your data into it with a dump.`
                          : `For a database you depend on we recommend several instances, but this location offers no new ${engineLabel(engine)} database with more. Ask your operator.`}{" "}
                    <Link to="/docs/guides/high-availability" className="underline underline-offset-4">What stops when</Link>
                  </p>
                ) : null}
                <Button size="sm" variant="outline" onClick={() => setResizeOpen(true)}>Resize</Button>
                {supports(engine, "RESIZE_STORAGE") && (
                  <Button size="sm" variant="outline" onClick={() => setStorageOpen(true)}>Resize storage</Button>
                )}
                {supports(engine, "SCALE_REPLICAS") && (
                  <Button size="sm" variant="outline" onClick={() => setReplicasOpen(true)}>Scale replicas</Button>
                )}
                {(!autoscaleRefusal || autoscaleOn) && (
                  <Button size="sm" variant="outline" onClick={() => setAutoscaleOpen(true)}>{autoscaleRefusal ? "Turn off autoscale" : "Autoscale"}</Button>
                )}
                {supports(engine, "UPGRADE") && (
                  <Button size="sm" variant="outline" onClick={() => setUpgradeOpen(true)}>Upgrade version</Button>
                )}
                {supports(engine, "RESTART") && (
                  <Button size="sm" variant="outline" onClick={() => setRestartOpen(true)}>Restart</Button>
                )}
                {autoscaleRefusal && (
                  <p className={`basis-full text-sm ${autoscaleOn ? "text-warning-text" : "text-muted-foreground"}`} data-testid="db-autoscale-message">
                    {autoscaleRefusal}
                    {autoscaleOn && " It is still on for this database: it costs a fee and can keep other changes from taking effect. Turn it off."}
                  </p>
                )}
              </CardContent>
            </Card>

            <Card>
              <CardHeader><CardTitle className="text-base">Danger zone</CardTitle></CardHeader>
              <CardContent className="flex flex-wrap items-center gap-3">
                <Button size="sm" variant="destructive" onClick={onDeleted}>
                  <Trash2 className="size-4" /> Delete database
                </Button>
                <span className="text-xs text-muted-foreground">
                  {disksStay(engine) ? `You lose the database and its data for good. ${disksStay(engine)}`
                    : `Deletes the instance and its storage. ${engine === "mariadb" ? NO_RESTORE_AFTER_DELETE : "Backups already taken are kept until their retention expires."}`}
                </span>
              </CardContent>
            </Card>
          </TabsContent>

          <TabsContent value="connect" className="mt-4 space-y-4">
            <Card>
              <CardHeader><CardTitle className="text-base">Endpoint</CardTitle></CardHeader>
              <CardContent className="grid gap-3">
                <div className="flex flex-wrap items-center gap-2 text-sm">
                  <span className="text-muted-foreground">Read/write:</span>
                  {endpoint ? (
                    <>
                      <span className="font-mono text-xs">{endpoint}</span>
                      <Button variant="ghost" size="icon-sm" aria-label="Copy endpoint" onClick={() => void copyText(endpoint)}>
                        <Copy className="size-3.5" />
                      </Button>
                    </>
                  ) : (
                    <span className="flex items-center gap-1.5 text-xs text-muted-foreground">
                      <Loader2 className="size-3 animate-spin" /> Pending {"\u2014"} appears once the load balancer is programmed
                    </span>
                  )}
                </div>
                {supports(engine, "SET_READ_ENDPOINT") && (
                  <div className="flex flex-wrap items-center gap-2 text-sm">
                    <span className="text-muted-foreground">Read-only:</span>
                    {readEndpointOn ? (
                      <>
                        <span className="font-mono text-xs">
                          {(d.read_endpoint_host as string)
                            ? `${d.read_endpoint_host}:${engine === "postgresql" ? d.port : 3307}`
                            : "pending"}
                        </span>
                        {(d.read_endpoint_host as string) ? (
                          <Button
                            variant="ghost"
                            size="icon-sm"
                            aria-label="Copy read endpoint"
                            onClick={() => void copyText(`${d.read_endpoint_host}:${engine === "postgresql" ? d.port : 3307}`)}
                          >
                            <Copy className="size-3.5" />
                          </Button>
                        ) : null}
                      </>
                    ) : (
                      <span className="text-xs text-muted-foreground">Not enabled</span>
                    )}
                    {Number(d.replicas) > 1 ? (
                      <Button size="sm" variant="outline" onClick={() => setReadOpen(true)}>
                        {readEndpointOn ? "Remove" : "Add"}
                      </Button>
                    ) : (
                      <span className="text-xs text-muted-foreground">(needs more than one instance)</span>
                    )}
                  </div>
                )}
                <dl className="grid gap-x-8 gap-y-3 text-sm sm:grid-cols-2">
                  <DbRow k="Allowed CIDRs" v={((d.allowed_cidrs as string[]) ?? []).join(", ") || "no restriction"} mono />
                </dl>
                <MaintenanceAccess access={d.platform_access} />
                <div className="flex flex-wrap gap-2">
                  <Button size="sm" onClick={() => conn.mutate()} disabled={conn.isPending || !!connInfo}>
                    {conn.isPending ? "Fetching\u2026" : "Show connection info"}
                  </Button>
                  <Button size="sm" variant="outline" onClick={() => setCidrsOpen(true)}>Allowed CIDRs</Button>
                  {supports(engine, "RESET_PASSWORD") && (
                    <Button size="sm" variant="outline" onClick={() => setResetOpen(true)}>Reset password</Button>
                  )}
                  {engine === "opensearch" && (
                    <>
                      <Button size="sm" variant="outline" onClick={() => setSsoOpen(true)}>Configure SSO</Button>
                      <Button size="sm" variant="outline" onClick={() => setDomainOpen(true)}>Custom domain</Button>
                      <Button size="sm" variant="outline" onClick={() => setPoliciesOpen(true)}>Index policies</Button>
                    </>
                  )}
                </div>
              </CardContent>
            </Card>
          </TabsContent>

          {supports(engine, "MANAGE_ACCESS") && (
            <TabsContent value="access" className="mt-4">
              <Card>
                <CardHeader><CardTitle className="text-base">{accessLabel(engine)}</CardTitle></CardHeader>
                <CardContent className="grid gap-3">
                  {hasLogicalDatabases(engine) && (
                    <div className="grid gap-1">
                      <div className="text-xs text-muted-foreground">Databases</div>
                      {((d.databases as AccessDatabase[]) ?? []).length === 0 ? (
                        <p className="text-sm text-muted-foreground">None yet.</p>
                      ) : (
                        <div className="flex flex-wrap gap-2">
                          {((d.databases as AccessDatabase[]) ?? []).map((x) => (
                            <Badge key={x.name} variant="outline" className="font-mono">{x.name}</Badge>
                          ))}
                        </div>
                      )}
                    </div>
                  )}
                  <div className="grid gap-1">
                    <div className="text-xs text-muted-foreground">Users</div>
                    {((d.users as AccessUser[]) ?? []).length === 0 ? (
                      <p className="text-sm text-muted-foreground">None yet.</p>
                    ) : (
                      <div className="flex flex-wrap gap-2">
                        {((d.users as AccessUser[]) ?? []).map((u) => (
                          <Badge key={u.name} variant="outline" className="font-mono">{u.login || u.name}</Badge>
                        ))}
                      </div>
                    )}
                  </div>
                  {removing.length > 0 && (
                    <div role="status" className="grid gap-1 text-sm">
                      <div className="text-xs text-muted-foreground">Being removed</div>
                      {removing.map((u) => (
                        <p key={u.name} className="[overflow-wrap:anywhere]">
                          <span className="font-mono">{u.name}</span>{u.message && <>: the database refuses: <bdi>{u.message}</bdi></>}
                        </p>
                      ))}
                      <p className="text-xs text-muted-foreground">
                        While the database runs, the old password stops working within a minute. If the database is away, the removal goes on when it is back.
                      </p>
                    </div>
                  )}
                  <div>
                    <Button size="sm" onClick={() => setAccessOpen(true)}>Manage</Button>
                  </div>
                  {engine === "postgresql" && d.status === "READY" && <DatabaseUnmanagedUsers key={extensionKey} identity={extensionKey} act={act} />}
                </CardContent>
              </Card>
            </TabsContent>
          )}

          {extensionTab && (
            <TabsContent value="extensions" className="mt-4 space-y-4">
              <DatabaseExtensions key={extensionKey} identity={extensionKey} act={act} db={d} choices={choices} manage={manage} onUpdated={onRuntimeChange}
                readStatistics={async (database) => (await act("GET_QUERY_STATISTICS", { database })).result} />
            </TabsContent>
          )}

          {supports(engine, "BACKUP") && backupConfigured && (
            <TabsContent value="backups" className="mt-4">
              <DatabaseBackups pid={pid} resource={resource} scope={backupScope} service={backupService} offered={backupOffered} />
            </TabsContent>
          )}

          {paramDefs.length > 0 && (
            <TabsContent value="config" className="mt-4">
              <Card>
                <CardHeader><CardTitle className="text-base">Runtime configuration</CardTitle></CardHeader>
                <CardContent className="grid gap-3">
                  {Object.keys((d.parameters as Record<string, string>) ?? {}).length === 0 ? (
                    <p className="text-sm text-muted-foreground">
                      Everything is on the engine defaults.
                    </p>
                  ) : (
                    <dl className="grid gap-x-8 gap-y-2 text-sm sm:grid-cols-2">
                      {Object.entries((d.parameters as Record<string, string>) ?? {}).map(([k, v]) => (
                        <DbRow key={k} k={k} v={String(v)} mono />
                      ))}
                    </dl>
                  )}
                  <div>
                    <Button size="sm" onClick={() => setParamsOpen(true)}>Edit configuration</Button>
                  </div>
                </CardContent>
              </Card>
            </TabsContent>
          )}

          <TabsContent value="logs" className="mt-4">
            <LogsPanel pid={pid} scope={scope} resourceId={resource.id} />
          </TabsContent>
        </Tabs>
      </div>

      {resizeOpen && (
        <ResizeDialog
          oneInstance={oneInstance}
          cpu={String(d.cpu ?? "")}
          memory={String(d.memory_gib ?? "")}
          onClose={() => setResizeOpen(false)}
          onSubmit={async (cpu, memoryGiB) => {
            await act("RESIZE", { cpu, memoryGiB })
            onPatch({ cpu, memory_gib: memoryGiB, status: "PROGRESSING" })
            toast.success("Resize started")
            setResizeOpen(false)
          }}
        />
      )}

      {storageOpen && (
        <ResizeStorageDialog
          current={Number(d.storage_gib) || 1}
          diskFull={diskFull}
          restarts={growthRestarts(engine, d.storage_restarts === true)}
          backupNote={backupCeiling(offer)}
          onClose={() => setStorageOpen(false)}
          onSubmit={async (storageGiB) => {
            await act("RESIZE_STORAGE", { storageGiB })
            onPatch({ storage_gib: storageGiB, storage_shortfall: undefined, status: "PROGRESSING", ...(disk && { disk: { state: "unknown" } }) })
            toast.success("Storage resize started")
            setStorageOpen(false)
          }}
        />
      )}

      {upgradeOpen && (
        <UpgradeVersionDialog
          engine={engine}
          oneInstance={oneInstance}
          current={String(d.version ?? "")}
          offered={(engines[engine]?.versions ?? []).filter(Boolean)}
          backupsOn={backupsOn}
          onClose={() => setUpgradeOpen(false)}
          onSubmit={async (version, backupFirst) => {
            await act("UPGRADE", { version, backupFirst })
            onPatch({ version, status: "PROGRESSING" })
            toast.success(backupFirst ? "Backup and upgrade started" : "Upgrade started")
            setUpgradeOpen(false)
          }}
        />
      )}

      {imageOpen && (
        <SystemImageDialog
          replicas={replicas}
          backupsOn={backupsOn}
          onClose={() => setImageOpen(false)}
          onSubmit={async (rebuildIndexes) => {
            await act("UPDATE_SYSTEM_IMAGE", rebuildIndexes ? { rebuildIndexes } : {})
            onPatch({ system_image_update: false, system_image_updating: true, system_image_error: undefined, status: "PROGRESSING", notice: "The system image is being updated. Do not create tables or indexes until this message is gone." })
            toast.success("System image update started")
            setImageOpen(false)
          }}
        />
      )}

      {replicasOpen && (
        <ScaleReplicasDialog
          engine={engine}
          current={Number(d.replicas) || 1}
          allowed={growing ? allowedReplicas.filter((n) => n <= replicas) : allowedReplicas}
          placementNote={placementNote}
          interruption={engine === "postgresql" || engine === "ferretdb"
            ? closesConnections(d.shutdown_wait_seconds)
            : "The database then takes no writes for some seconds."}
          onClose={() => setReplicasOpen(false)}
          onSubmit={async (replicas) => {
            await act("SCALE_REPLICAS", { replicas })
            onPatch({ replicas, storage_shortfall: undefined, status: "PROGRESSING" })
            toast.success("Replica change started")
            setReplicasOpen(false)
          }}
        />
      )}

      {autoscaleOpen && (
        <AutoscaleDialog
          engine={engine}
          oneInstance={oneInstance}
          d={d}
          limits={limits}
          refusal={autoscaleRefusal}
          onClose={() => setAutoscaleOpen(false)}
          onSubmit={async (data) => {
            await act("SET_AUTOSCALE", data)
            onPatch({
              status: "UPDATING",
              autoscale_enabled: data.enabled ? 1 : 0,
              autoscale_max_cpu: data.maxCpu,
              autoscale_max_memory_gib: data.maxMemoryGiB,
              autoscale_max_storage_gib: data.maxStorageGiB,
            })
            toast.success(data.enabled ? "Autoscale enabled" : "Autoscale disabled")
            setAutoscaleOpen(false)
          }}
        />
      )}

      {accessOpen && (
        <AccessDialog
          pid={pid}
          scope={scope}
          resource={resource}
          engine={engine}
          databases={((d.databases as AccessDatabase[]) ?? [])}
          users={((d.users as AccessUser[]) ?? [])}
          roles={((d.os_roles as AccessRole[]) ?? [])}
          onClose={() => setAccessOpen(false)}
          backupsOn={backupsOn}
          onSubmit={async (body) => {
            const res = await act("MANAGE_ACCESS", body)
            onPatch({
              databases: body.databases, users: body.users, os_roles: body.roles, sync_status: "OutOfSync",
              ...(engine === "postgresql" ? { removing_users: [...removing, ...body.expected.users].filter((u) => !body.users.some((x) => x.name === u.name)).map(({ name }) => ({ name })) } : {}),
            })
            const creds = (res as { credentials?: Record<string, string> }).credentials
            if (creds && Object.keys(creds).length > 0) setNewCredentials(creds)
            toast.success("Databases and users updated")
            setAccessOpen(false)
          }}
          onRotate={async (username) => {
            const res = await act("RESET_USER_PASSWORD", { username })
            const r = res as { username?: string; password?: string }
            if (r.password) setNewCredentials({ [r.username ?? username]: r.password })
            toast.success(`Password rotated for ${username}`)
          }}
        />
      )}

      {paramsOpen && (
        <ParametersDialog
          defs={paramDefs}
          oneInstance={oneInstance}
          neverRestarts={neverRestarts}
          current={(d.parameters as Record<string, string>) ?? {}}
          onClose={() => setParamsOpen(false)}
          onSubmit={async (params) => {
            const res = await act("SET_PARAMETERS", { parameters: params })
            onPatch({ parameters: params, sync_status: "OutOfSync" })
            toast.success(
              neverRestarts ? "Configuration saved"
                : (res as { restarts?: boolean }).restarts
                  ? "Configuration applied — the database will restart"
                  : "Configuration applied",
            )
            setParamsOpen(false)
          }}
        />
      )}

      {readOpen && (
        <Dialog open onOpenChange={(o) => !o && setReadOpen(false)}>
          <DialogContent>
            <DialogHeader>
              <DialogTitle>{readEndpointOn ? "Disable read endpoint" : "Add read endpoint"}</DialogTitle>
              <DialogDescription>
                {readEndpointOn
                  ? "Removes the read-only endpoint. Anything still pointed at it loses its connection."
                  : engine === "postgresql"
                    ? "Adds a second endpoint that serves replicas only, so reads keep off the primary. It runs on its own load balancer, which is billed separately."
                    : "Adds a read-only endpoint on port 3307 of the address you already have. It reuses the same load balancer, so it costs nothing extra."}
              </DialogDescription>
            </DialogHeader>
            <DialogFooter>
              <Button variant="outline" onClick={() => setReadOpen(false)}>Cancel</Button>
              <Button
                variant={readEndpointOn ? "destructive" : "default"}
                onClick={() =>
                  act("SET_READ_ENDPOINT", { enabled: !readEndpointOn })
                    .then(() => {
                      onPatch({ read_endpoint: !readEndpointOn, sync_status: "OutOfSync" })
                      toast.success(readEndpointOn ? "Read endpoint removed" : "Read endpoint added")
                      setReadOpen(false)
                    })
                    .catch((e: Error) => toast.error(e.message))
                }
              >
                {readEndpointOn ? "Remove" : "Add"}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}

      {policiesOpen && (
        <IndexPoliciesDialog
          policies={((d.index_policies as IndexPolicy[]) ?? [])}
          onClose={() => setPoliciesOpen(false)}
          onSubmit={async (policies) => {
            await act("SET_INDEX_POLICIES", { policies })
            onPatch({ index_policies: policies, sync_status: "OutOfSync" })
            toast.success("Index policies updated")
            setPoliciesOpen(false)
          }}
        />
      )}

      {newCredentials && (
        <NewCredentialsDialog creds={newCredentials} onClose={() => setNewCredentials(null)} />
      )}

      {ssoOpen && (
        <SsoDialog
          onClose={() => setSsoOpen(false)}
          onSubmit={async (data) => {
            await act("SET_SSO", data)
            onPatch({ status: "UPDATING" })
            toast.success("SSO configuration update started")
            setSsoOpen(false)
          }}
        />
      )}

      {domainOpen && (
        <CustomDomainDialog
          onClose={() => setDomainOpen(false)}
          onSubmit={async (data) => {
            await act("SET_CUSTOM_DOMAIN", data)
            onPatch({ status: "UPDATING" })
            toast.success(data.domain ? "Custom domain update started" : "Custom domain removed")
            setDomainOpen(false)
          }}
        />
      )}

      {cidrsOpen && (
        <CidrsDialog
          title="Allowed CIDRs"
          help={ALLOWED_CIDRS_HELP}
          initial={(d.allowed_cidrs as string[]) ?? []}
          platformAccess={platformAccess}
          refusal={locationUnknown && "The location of this database could not be determined, so its allowed CIDRs cannot be changed here. Ask your operator."}
          onClose={() => setCidrsOpen(false)}
          onSubmit={async (allowedCidrs) => {
            await act("SET_ALLOWED_CIDRS", { allowedCidrs })
            onPatch({ allowed_cidrs: allowedCidrs })
            toast.success("Allowed CIDRs updated")
            setCidrsOpen(false)
          }}
        />
      )}

      {/* Restart — brief interruption, so confirm */}
      <Dialog open={restartOpen} onOpenChange={setRestartOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Restart database</DialogTitle>
            <DialogDescription>
              Restarts “{name}”. {engine === "mariadb"
                ? "Connections are dropped; with a single replica the database is briefly unavailable."
                : `${closesConnections(d.shutdown_wait_seconds)} With a single replica the database is usually back about half a minute after that. Your application must reconnect.`}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setRestartOpen(false)}>Cancel</Button>
            <Button onClick={() => restart.mutate()} disabled={restart.isPending}>
              {restart.isPending ? "Restarting…" : "Restart"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Rebuild an instance — deletes its copy, so confirm */}
      <Dialog open={rebuilding !== null} onOpenChange={(o) => !o && setRebuilding(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Rebuild instance</DialogTitle>
            <DialogDescription>
              Deletes the instance {rebuilding} with its copy of the data and makes a new one from the primary, under a new name.
              Writes that only this instance has are lost. The primary and the other instances keep serving. How long it takes
              depends on the size of the database.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setRebuilding(null)}>Cancel</Button>
            <Button variant="destructive" onClick={() => rebuilding && rebuild.mutate(rebuilding)} disabled={rebuild.isPending}>
              {rebuild.isPending ? "Starting…" : "Rebuild"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Reset password — invalidates the current credentials, so confirm */}
      <Dialog open={resetOpen} onOpenChange={setResetOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Reset password</DialogTitle>
            <DialogDescription>
              Generates a new password for the database user. Everything using the current
              password stops authenticating — the new one is shown exactly once.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setResetOpen(false)}>Cancel</Button>
            <Button variant="destructive" onClick={() => resetPassword.mutate()} disabled={resetPassword.isPending}>
              {resetPassword.isPending ? "Resetting…" : "Reset password"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* The show-once result of RESET_PASSWORD */}
      <Dialog open={newPassword !== null} onOpenChange={(o) => !o && setNewPassword(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>New password</DialogTitle>
            <DialogDescription>
              Copy it now — it is not stored and cannot be shown again.
            </DialogDescription>
          </DialogHeader>
          <div className="flex items-center gap-2 py-2">
            <Input readOnly className="font-mono text-xs" value={newPassword ?? ""} onFocus={(e) => e.currentTarget.select()} />
            <Button variant="outline" size="icon" aria-label="Copy password" onClick={() => void copyText(newPassword ?? "")}>
              <Copy className="size-4" />
            </Button>
          </div>
          <DialogFooter>
            <Button onClick={() => setNewPassword(null)}>Done</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}

// ── connection info (masked password + copy; values live only in mutation state) ──
function ConnectionInfoCard({ info, onClose }: { info: ConnectionInfo; onClose: () => void }) {
  const [reveal, setReveal] = useState(false)
  const rows: Array<{ label: string; value: string; mono?: boolean }> = [
    { label: "Host", value: String(info.host ?? ""), mono: true },
    { label: "Port", value: info.port != null ? String(info.port) : "", mono: true },
    { label: "Database", value: String(info.dbname ?? ""), mono: true },
    { label: "Username", value: String(info.username ?? ""), mono: true },
  ]
  return (
    <div className="grid gap-2 border bg-card p-4">
      <div className="flex items-center justify-between">
        <span className="text-sm font-medium">Connection info</span>
        <Button variant="ghost" size="sm" onClick={onClose}>Hide</Button>
      </div>
      {rows.filter((r) => r.value).map((r) => (
        <div key={r.label} className="flex items-center justify-between gap-4 border-b py-1.5 text-sm last:border-b-0">
          <span className="text-muted-foreground">{r.label}</span>
          <span className="flex items-center gap-1">
            <span className={r.mono ? "font-mono text-xs" : ""}>{r.value}</span>
            <Button variant="ghost" size="icon-sm" aria-label={`Copy ${r.label}`} onClick={() => void copyText(r.value)}>
              <Copy className="size-3.5" />
            </Button>
          </span>
        </div>
      ))}
      {info.password ? (
        <div className="flex items-center justify-between gap-4 border-b py-1.5 text-sm last:border-b-0">
          <span className="text-muted-foreground">Password</span>
          <span className="flex items-center gap-1">
            <span className="font-mono text-xs">{reveal ? info.password : "••••••••••••"}</span>
            <Button variant="ghost" size="icon-sm" aria-label={reveal ? "Hide password" : "Reveal password"} onClick={() => setReveal(!reveal)}>
              {reveal ? <EyeOff className="size-3.5" /> : <Eye className="size-3.5" />}
            </Button>
            <Button variant="ghost" size="icon-sm" aria-label="Copy password" onClick={() => void copyText(info.password ?? "")}>
              <Copy className="size-3.5" />
            </Button>
          </span>
        </div>
      ) : null}
      {info.uri ? (
        <>
          <Button variant="outline" size="sm" className="justify-start" onClick={() => void copyText(info.uri ?? "")}>
            <Check className="size-4" /> Copy connection URI
          </Button>
          {info.engine === "postgresql" && (
            <p className="text-xs text-muted-foreground">
              PostgreSQL supports TLS; psql and common Go and Python drivers negotiate it by default with this URI.
              With Node.js <code>pg</code>, set <code>{"ssl: { rejectUnauthorized: false }"}</code> to encrypt the
              connection without verifying the server.
            </p>
          )}
        </>
      ) : null}
    </div>
  )
}

// ── action dialogs ───────────────────────────────────────────────────────────
function ResizeDialog({
  oneInstance, cpu: initialCpu, memory: initialMemory, onClose, onSubmit,
}: {
  oneInstance?: string // ONE_INSTANCE, for a database that has one
  cpu: string
  memory: string
  onClose: () => void
  onSubmit: (cpu: number, memoryGiB: number) => Promise<void>
}) {
  const [cpu, setCpu] = useState(initialCpu)
  const [memory, setMemory] = useState(initialMemory)
  const [pending, setPending] = useState(false)
  const valid = Number(cpu) >= 1 && Number(memory) >= 1
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Resize database</DialogTitle>
          <DialogDescription>
            Changes the CPU/memory of every replica.{" "}
            {oneInstance ?? "Instances restart with a rolling update; with a single replica the database is briefly unavailable."}
          </DialogDescription>
        </DialogHeader>
        <div className="grid grid-cols-2 gap-3 py-2">
          <div className="grid gap-2">
            <Label htmlFor="rs-cpu">vCPU</Label>
            <Input id="rs-cpu" type="number" min={1} value={cpu} onChange={(e) => setCpu(e.target.value)} />
          </div>
          <div className="grid gap-2">
            <Label htmlFor="rs-mem">Memory (GiB)</Label>
            <Input id="rs-mem" type="number" min={1} value={memory} onChange={(e) => setMemory(e.target.value)} />
          </div>
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button
            onClick={() => {
              setPending(true)
              onSubmit(Number(cpu), Number(memory))
                .catch((e: Error) => toast.error(e.message))
                .finally(() => setPending(false))
            }}
            disabled={!valid || pending}
          >
            {pending ? "Applying…" : "Resize"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// What a larger disk does to the instances that run; "" for nothing. For a MariaDB the server says it (growthRestarts in
// internal/cloud/dbaas/diskfull.go).
function growthRestarts(engine: string, restarts: boolean): string {
  if (engine === "mysql") return " The instances of this database can restart one after another for it. With one instance the database is away while that one restarts."
  if (engine === "mariadb" && restarts)
    return " The instances of this database restart one after another for it, the one that takes the writes last. Open connections close, and nobody can write for a short time."
  return ""
}

function ResizeStorageDialog({
  current, diskFull, restarts, backupNote, onClose, onSubmit,
}: {
  current: number
  diskFull: boolean
  restarts: string
  backupNote?: string
  onClose: () => void
  onSubmit: (storageGiB: number) => Promise<void>
}) {
  // Empty while the disk is full: sending the size it has is the exception there, never what one click does.
  const [storage, setStorage] = useState(diskFull ? "" : String(current))
  const [pending, setPending] = useState(false)
  // Grow-only is STRICT server-side: the current value is taken only while the disk is full, when an earlier growth may
  // not have reached the volumes. The server says so when it has.
  const min = diskFull ? current : current + 1
  const valid = Number(storage) >= min
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Resize storage</DialogTitle>
          <DialogDescription>
            Grows the database volume online. Storage can only grow — shrinking is not possible.{restarts}
            {diskFull && ` The disk is full: enter a larger size. If you grew it to ${current} GiB just now, wait a few minutes first. If nothing happened since, send ${current} again.`}
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-2 py-2">
          <Label htmlFor="rs-storage">Storage (GiB, current: {current})</Label>
          <Input id="rs-storage" type="number" min={min} value={storage} onChange={(e) => setStorage(e.target.value)} />
          {backupNote && <p role="note" className="text-xs text-muted-foreground">{backupNote}</p>}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button
            onClick={() => {
              setPending(true)
              onSubmit(Number(storage))
                .catch((e: Error) => toast.error(e.message))
                .finally(() => setPending(false))
            }}
            disabled={!valid || pending}
          >
            {pending ? "Applying…" : "Resize storage"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function UpgradeVersionDialog({
  engine, oneInstance, current, offered, backupsOn, onClose, onSubmit,
}: {
  engine: string
  oneInstance?: string // ONE_INSTANCE, for a database that has one
  current: string
  offered: string[]
  backupsOn: boolean
  onClose: () => void
  onSubmit: (version: string, backupFirst: boolean) => Promise<void>
}) {
  // Only strictly newer catalog versions are valid targets — the server rejects anything else.
  const targets = offered.filter((v) => versionGt(v, current))
  const [sel, setSel] = useState("")
  const version = targets.includes(sel) ? sel : targets[0] ?? ""
  const [pending, setPending] = useState(false)
  // Default ON for the one action that cannot be undone.
  const [backupFirst, setBackupFirst] = useState(backupsOn)
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Upgrade version</DialogTitle>
          <DialogDescription>
            Upgrades {engineLabel(engine)} from version {current} to a newer offered version.
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-2 py-2">
          <Label>Target version (current: {current})</Label>
          {targets.length === 0 ? (
            <p className="text-sm text-muted-foreground">Already on the newest offered version.</p>
          ) : (
            <Select value={version} onValueChange={setSel}>
              <SelectTrigger>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {targets.map((v) => (
                  <SelectItem key={v} value={v}>{v}</SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
          <p className="text-xs text-muted-foreground">
            {oneInstance ?? "The database pods roll onto the new engine image; expect a brief failover."} The
            endpoint does not change. Downgrades are not possible.
          </p>
        </div>
        {backupsOn && (
          <BackupFirstToggle on={backupFirst} setOn={setBackupFirst} what="the upgrade" />
        )}
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button
            onClick={() => {
              setPending(true)
              onSubmit(version, backupFirst && backupsOn)
                .catch((e: Error) => toast.error(e.message))
                .finally(() => setPending(false))
            }}
            disabled={!version || pending}
          >
            {pending ? "Upgrading…" : "Upgrade"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// The server looks into the database first and can refuse with a list of objects to act on, so a refusal stays here.
function SystemImageDialog({ replicas, backupsOn, onClose, onSubmit }: {
  replicas: number
  backupsOn: boolean
  onClose: () => void
  onSubmit: (indexes?: IndexName[]) => Promise<void>
}) {
  const [preview, setPreview] = useState<ImagePreview>()
  const [approved, setApproved] = useState(false)
  const indexes = preview?.indexes ?? []
  const canRebuild = preview?.reason === "indexes_need_rebuild" && indexes.length > 0
  const update = useMutation({
    mutationFn: () => onSubmit(canRebuild && approved ? indexes.map(({ database, name }) => ({ database, name })) : undefined),
    onError: (e: Error) => {
      setApproved(false)
      setPreview(e instanceof ApiError && e.status === 409 ? e.details as ImagePreview : undefined)
    },
  })
  return (
    <Dialog open onOpenChange={(o) => !o && !update.isPending && onClose()}>
      <DialogContent className="max-h-[85vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Update system image</DialogTitle>
          <DialogDescription>
            Moves the database to an image that still gets fixes, with the newest minor release of its major version. The data
            and the address stay the same.
          </DialogDescription>
        </DialogHeader>
        <ul className="list-disc space-y-2 pl-5 text-sm">
          <li>
            ProxCloud first looks into every logical database. When an index, a constraint or a generated column uses
            something that is not proven to give the same result on the new image, such as a function of your own, it names it
            and changes nothing. For ordinary indexes that ProxCloud can create again, you can approve a rebuild here.
            Unique indexes, constraints and partitioned tables still need your attention.
          </li>
          <li>
            The new image does not know some old names of time zones, such as Asia/Saigon or US/Eastern. An application that
            signs in with one is refused or gets another time without an error. So is a query that names one. Change them to the
            present names first, such as Asia/Ho_Chi_Minh or America/New_York. ProxCloud checks only the TimeZone settings of
            databases and roles, not your functions, views and queries.
          </li>
          <li>
            If you use pgcrypto: the new image cannot read values encrypted with bf, des or cast5, nor make md4 and whirlpool
            digests. Encrypt such values again with aes first.
          </li>
          <li>
            {replicas > 1
              ? "The replicas restart first. Where the database then hands over to one of them, nobody could write for 10 and 18 seconds on two test sites. Where it does not hand over yet, nobody can write until the primary is back and its machine has downloaded the new image."
              : "The database is away while it restarts, and until the new image is downloaded. If the download fails, it stays away until your platform operator helps."}{" "}
            Open connections are closed. Your application must reconnect.
          </li>
          <li>
            {backupsOn
              ? "Take a backup first and wait until it is complete. A restore to a time before the update opens on the old image, as the database was then."
              : "This database has no backups. Turn them on and take one first, or make a dump."}
          </li>
          <li>
            Let a running migration end first, and do not create tables, indexes or logical databases until the page no longer
            says that the update runs.
          </li>
          <li>You cannot go back to the old image, only restore a backup from before the update into a new database.</li>
        </ul>
        {update.isError && <p role="alert" className="text-sm break-words text-destructive">{update.error.message}</p>}
        {indexes.length > 0 && (
          <div className="space-y-2 text-sm">
            <p>{canRebuild ? "Indexes to rebuild" : "These indexes can be rebuilt once you resolve the blockers above:"}</p>
            <ul className="max-h-48 space-y-1 overflow-auto break-words font-mono text-xs">
              {indexes.map(({ database, name, table, size, noRows }) => (
                <li key={JSON.stringify([database, name])}>
                  {database}.{name} on {table} ({size.toLocaleString()} bytes)
                  {noRows && <span className="block font-sans">No matching rows were available to test this index.</span>}
                </li>
              ))}
            </ul>
            {canRebuild && (
              <label className="flex items-start gap-2">
                <input type="checkbox" checked={approved} onChange={(e) => setApproved(e.target.checked)} disabled={update.isPending} className="mt-1" />
                Rebuild these indexes for me. ProxCloud removes them now and recreates them only when every instance runs the requested image. Your data stays; searches that use these indexes are slower until then.
              </label>
            )}
          </div>
        )}
        <DialogFooter>
          <Button variant="outline" onClick={onClose} disabled={update.isPending}>Cancel</Button>
          <Button onClick={() => update.mutate()} disabled={update.isPending || (canRebuild && !approved)}>
            {update.isPending ? "Checking…" : canRebuild ? "Update and rebuild" : "Check and update"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function ScaleReplicasDialog({
  engine, current, allowed, placementNote, interruption, onClose, onSubmit,
}: {
  engine: string
  current: number
  allowed: number[]
  placementNote?: string
  interruption: string
  onClose: () => void
  onSubmit: (replicas: number) => Promise<void>
}) {
  const [picked, setSel] = useState(String(current))
  // The row is read again while the dialog is open: a choice it no longer offers is not sent.
  const sel = allowed.includes(Number(picked)) ? picked : String(current)
  const [pending, setPending] = useState(false)
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Scale replicas</DialogTitle>
          <DialogDescription>
            Changes the number of database instances. {instancesNote(engine, true) || "Scaling to 1 removes the standby replicas — the data itself is kept."}{" "}
            When you add instances, those that run can be replaced once after the new ones are
            ready. {interruption} Your application must reconnect.
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-2 py-2">
          <Label>Replicas (current: {current})</Label>
          <Select value={sel} onValueChange={setSel}>
            <SelectTrigger>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {allowed.map((n) => (
                <SelectItem key={n} value={String(n)}>
                  {replicaLabel(engine, n, true)}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          {Number(sel) > 1 && placementNote ? <p role="note" className="text-xs text-muted-foreground">{placementNote}</p> : null}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button
            onClick={() => {
              setPending(true)
              onSubmit(Number(sel))
                .catch((e: Error) => toast.error(e.message))
                .finally(() => setPending(false))
            }}
            disabled={Number(sel) === current || pending}
          >
            {pending ? "Applying…" : "Apply"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// All engines — opt-in vertical autoscale (SET_AUTOSCALE) with customer-set ceilings.
// Ceilings sit in [current size, provider databaseLimits]; the disk leg only exists where
// RESIZE_STORAGE does (valkey/opensearch hide it), and 0/empty storage = disk leg off.
// With a refusal (the location cannot autoscale) all it does is turn autoscale off.
function AutoscaleDialog({
  engine, oneInstance, d, limits, refusal, onClose, onSubmit,
}: {
  engine: string
  oneInstance?: string // ONE_INSTANCE, for a database that has one
  d: Db
  limits?: DatabaseLimits
  refusal?: string
  onClose: () => void
  onSubmit: (data: { enabled: boolean; maxCpu: number; maxMemoryGiB: number; maxStorageGiB: number }) => Promise<void>
}) {
  const curCpu = Number(d.cpu) || 1
  const curMemory = Number(d.memory_gib) || 1
  const curStorage = Number(d.storage_gib) || 0
  const capCpu = limits?.maxCpu || 0
  const capMemory = limits?.maxMemoryGiB || 0
  const capStorage = limits?.maxStorageGiB || 0
  const hasDisk = supports(engine, "RESIZE_STORAGE")

  // The refusal can arrive with the service list while the dialog is open, so it is read on every render.
  const [wanted, setWanted] = useState(Number(d.autoscale_enabled) === 1)
  const enabled = wanted && !refusal
  const [maxCpu, setMaxCpu] = useState(String(Number(d.autoscale_max_cpu) || curCpu))
  const [maxMemory, setMaxMemory] = useState(String(Number(d.autoscale_max_memory_gib) || curMemory))
  const [maxStorage, setMaxStorage] = useState(Number(d.autoscale_max_storage_gib) ? String(d.autoscale_max_storage_gib) : "")
  const [pending, setPending] = useState(false)

  const cpuOk = Number(maxCpu) >= curCpu && (!capCpu || Number(maxCpu) <= capCpu)
  const memoryOk = Number(maxMemory) >= curMemory && (!capMemory || Number(maxMemory) <= capMemory)
  const storageN = Number(maxStorage) || 0 // 0/empty = disk leg off
  const storageOk = !hasDisk || storageN === 0 || (storageN >= curStorage && (!capStorage || storageN <= capStorage))
  const valid = !enabled || (cpuOk && memoryOk && storageOk)

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{refusal ? "Turn off autoscale" : "Autoscale"}</DialogTitle>
          <DialogDescription>
            {refusal ? (
              "The hourly fee for autoscale ends. Changes that waited, such as a new size, take effect now and can restart the database. Autoscale cannot be turned on again at this location."
            ) : (
              <>
                Scales up automatically within your limits (VPA-guided, never scales down; storage
                grows at 80% full). Billed at the size actually scaled to, plus a small hourly fee
                while enabled. {oneInstance}
              </>
            )}
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-4 py-2">
          {!refusal && (
            <div className="flex items-center justify-between">
              <Label htmlFor="as-enabled">Enable autoscale</Label>
              <Switch id="as-enabled" checked={enabled} onCheckedChange={setWanted} />
            </div>
          )}
          {enabled && (
            <>
              <div className="grid grid-cols-2 gap-3">
                <div className="grid gap-2">
                  <Label htmlFor="as-cpu">Max vCPU (current: {curCpu})</Label>
                  <Input
                    id="as-cpu" type="number" min={curCpu} max={capCpu || undefined}
                    value={maxCpu} onChange={(e) => setMaxCpu(e.target.value)}
                  />
                </div>
                <div className="grid gap-2">
                  <Label htmlFor="as-mem">Max RAM (GiB, current: {curMemory})</Label>
                  <Input
                    id="as-mem" type="number" min={curMemory} max={capMemory || undefined}
                    value={maxMemory} onChange={(e) => setMaxMemory(e.target.value)}
                  />
                </div>
              </div>
              {!cpuOk && (
                <p className="text-xs text-destructive">
                  Max vCPU must be at least the current {curCpu}{capCpu ? ` and at most ${capCpu}` : ""}.
                </p>
              )}
              {!memoryOk && (
                <p className="text-xs text-destructive">
                  Max RAM must be at least the current {curMemory} GiB{capMemory ? ` and at most ${capMemory} GiB` : ""}.
                </p>
              )}
              {hasDisk && (
                <div className="grid gap-2">
                  <Label htmlFor="as-storage">Max storage (GiB, current: {curStorage})</Label>
                  <Input
                    id="as-storage" type="number" min={0} max={capStorage || undefined}
                    value={maxStorage} onChange={(e) => setMaxStorage(e.target.value)}
                    placeholder="0 — storage autoscale off"
                  />
                  {!storageOk ? (
                    <p className="text-xs text-destructive">
                      Max storage must be 0 (off) or at least the current {curStorage} GiB
                      {capStorage ? ` and at most ${capStorage} GiB` : ""}.
                    </p>
                  ) : (
                    <p className="text-xs text-muted-foreground">Empty or 0 leaves storage autoscale off.</p>
                  )}
                </div>
              )}
            </>
          )}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button
            onClick={() => {
              setPending(true)
              onSubmit({
                enabled,
                maxCpu: Number(maxCpu) || 0,
                maxMemoryGiB: Number(maxMemory) || 0,
                maxStorageGiB: hasDisk ? storageN : 0,
              })
                .catch((e: Error) => toast.error(e.message))
                .finally(() => setPending(false))
            }}
            disabled={!valid || pending}
          >
            {pending ? "Applying…" : refusal ? "Turn off" : "Apply"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

type AccessDatabase = { name: string; owner?: string }
type AccessRole = { name: string; indexPatterns?: string[]; actions?: string[] }
type IndexPolicy = {
  name: string
  indexPatterns?: string[]
  deleteAfterDays?: number
  rolloverGiB?: number
  rolloverDays?: number
}

// OpenSearch ACTION GROUPS a custom role may grant — mirrors osActionGroups server-side.
// Action groups, never raw action strings: "indices:admin/*" is a management grant wearing an
// index permission costume.
const OPENSEARCH_ACTIONS = ["read", "search", "write", "crud", "create_index", "delete", "manage"]
type AccessUser = { name: string; login?: string; databases?: string[]; roles?: string[] }
type AccessChange = {
  databases: AccessDatabase[]; users: AccessUser[]; roles: AccessRole[]; backupFirst?: boolean
  // The lists as this window found them: the API refuses to replace others, which somebody changed since.
  expected: { databases: AccessDatabase[]; users: AccessUser[] }
}

// Built-in OpenSearch roles a customer may bind — mirrors the server-side allowlist in
// internal/cloud/dbaas/config.go openSearchRoles. Kept short: these are the ones that mean
// something without a custom role definition.
const OPENSEARCH_ROLES = [
  "all_access", "readall", "readall_and_monitor", "kibana_user", "kibana_read_only",
  "alerting_read_access", "alerting_full_access", "index_management_full_access",
]

// AccessDialog edits the WHOLE desired access list — the request is declarative, so anything
// removed here is removed on the database. Names are validated client-side with the same rule
// the server enforces (it is a SQL-safety gate there, not a nicety, so the message matches).
function AccessDialog({
  pid, scope, resource, engine, databases, users, roles, backupsOn, onClose, onSubmit, onRotate,
}: {
  pid: string
  scope: CloudScope | undefined
  resource: CloudResource
  engine: string
  databases: AccessDatabase[]
  users: AccessUser[]
  roles: AccessRole[]
  onClose: () => void
  backupsOn: boolean
  onSubmit: (body: AccessChange) => Promise<void>
  onRotate: (username: string) => Promise<void>
}) {
  const isSearch = engine === "opensearch"
  // valkey: ACL users only — one keyspace, nothing to grant per database and no roles.
  const usersOnly = engine === "valkey"
  const qc = useQueryClient()
  const [expected] = useState({ databases, users })
  const [dbs, setDbs] = useState<AccessDatabase[]>(databases)
  const [us, setUs] = useState<AccessUser[]>(users)
  const [rs, setRs] = useState<AccessRole[]>(roles)
  const [newDb, setNewDb] = useState("")
  const [newUser, setNewUser] = useState("")
  const [newRole, setNewRole] = useState("")
  const [newRolePatterns, setNewRolePatterns] = useState("")
  const [newRoleActions, setNewRoleActions] = useState<string[]>(["read"])
  const [pending, setPending] = useState(false)
  const [backupFirst, setBackupFirst] = useState(true)
  // MariaDB ships no log: a backup asked for together with the change would run after it, and the API refuses the pair.
  const canBackupFirst = backupsOn && engine !== "mariadb"

  const existing = new Set(users.map((u) => u.name))
  // Removing a database DROPS it — that is the only shape of this change that loses data, so
  // the safety backup is offered exactly then rather than on every rename.
  const removed = expected.databases.filter((d) => !dbs.find((x) => x.name === d.name)).map((d) => d.name)
  const removesData = removed.length > 0
  // So there the console waits for the backup, and sends the change only then.
  const backUpBefore = removesData && backupsOn && engine === "mariadb"
  const [step, setStep] = useState("") // how far that backup is, "" without one
  const [refusal, setRefusal] = useState("") // why nothing was removed after it: a wait of minutes outlasts a toast
  const wait = useRef<AbortController>(undefined)
  useEffect(() => () => wait.current?.abort(), [])
  const apply = async (before: boolean) => {
    const payload = {
      expected,
      // MariaDB has no owners. The API notes the first user there, and refuses one that is not in the list any more.
      databases: isSearch || usersOnly ? [] : engine === "mariadb" ? dbs.map((d) => us.some((u) => u.name === d.owner) ? d : { name: d.name }) : dbs,
      roles: isSearch ? rs : [],
      ...(canBackupFirst && removesData && backupFirst ? { backupFirst: true } : {}),
      users: us.map((u) => ({
        name: u.name,
        // valkey users carry neither grants nor roles — the server rejects both.
        // A database that goes takes its grants along: the API refuses a grant on one that is not in the list.
        ...(usersOnly ? {} : isSearch ? { roles: u.roles ?? [] } : { databases: (u.databases ?? []).filter((name) => dbs.some((d) => d.name === name)) }),
      })),
    }
    setPending(true)
    setRefusal("")
    try {
      if (before) {
        wait.current = new AbortController()
        const say = (text: string) => setStep(`${text} Keep this window open. If you close it before the backup is completed, nothing is removed.`)
        say("Asking for a backup.")
        await backUpFirst(pid, resource.id, scope, say, wait.current.signal)
        setStep("The backup is completed.")
      }
      await onSubmit(payload)
    } catch (e) {
      const { name, message } = e as Error
      if (name === "AbortError") return
      void qc.invalidateQueries({ queryKey: ["cloud", pid, "DATABASE_CLUSTER"] }) // refused over old lists: open the next window with new ones
      if (before) setRefusal(message)
      else toast.error(message)
    } finally {
      setPending(false)
      setStep("")
    }
  }
  const addDb = () => {
    const name = newDb.trim()
    if (!IDENT_RE.test(name)) return toast.error("Use lower-case letters, digits and underscores; start with a letter")
    if (dbs.some((d) => d.name === name)) return toast.error(`${name} already exists`)
    setDbs([...dbs, { name }])
    setNewDb("")
  }
  const addUser = () => {
    const name = newUser.trim()
    if (!IDENT_RE.test(name)) return toast.error("Use lower-case letters, digits and underscores; start with a letter")
    if (us.some((u) => u.name === name)) return toast.error(`${name} already exists`)
    setUs([...us, { name, databases: [], roles: [] }])
    setNewUser("")
  }
  const addRole = () => {
    const name = newRole.trim()
    const patterns = newRolePatterns.split(",").map((v) => v.trim()).filter(Boolean)
    if (!IDENT_RE.test(name)) return toast.error("Use lower-case letters, digits and underscores; start with a letter")
    if (OPENSEARCH_ROLES.includes(name)) return toast.error(`${name} is a built-in role name`)
    if (rs.some((r) => r.name === name)) return toast.error(`${name} already exists`)
    if (patterns.length === 0) return toast.error("At least one index pattern is required")
    if (newRoleActions.length === 0) return toast.error("At least one permission is required")
    setRs([...rs, { name, indexPatterns: patterns, actions: newRoleActions }])
    setNewRole("")
    setNewRolePatterns("")
  }
  const toggle = (user: AccessUser, key: "databases" | "roles", value: string) => {
    const list = user[key] ?? []
    const next = list.includes(value) ? list.filter((v) => v !== value) : [...list, value]
    setUs(us.map((u) => (u.name === user.name ? { ...u, [key]: next } : u)))
  }

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}
      hasDraft={removesData || us !== expected.users || rs.length !== roles.length || newRoleActions.join() !== "read"}>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-2xl" onInteractOutside={(e) => { if (step) e.preventDefault() }}>
        <DialogHeader>
          <DialogTitle>{accessLabel(engine)}</DialogTitle>
          <DialogDescription>
            {isSearch
              ? "Logins on this OpenSearch cluster and the built-in roles bound to them. New users get a password once, shown after you apply."
              : usersOnly
                ? "Additional accounts that can authenticate to this instance. New users get a password once, shown after you apply."
                : "Logical databases inside this instance and the logins that may use them. New users get a password once, shown after you apply."}
          </DialogDescription>
        </DialogHeader>

        <fieldset className="grid min-w-0 gap-5 py-2" disabled={!!step}>
          {!isSearch && !usersOnly && (
            <div className="grid gap-2">
              <Label>Databases</Label>
              {dbs.length === 0 ? (
                <p className="text-xs text-muted-foreground">No databases yet.</p>
              ) : (
                dbs.map((db) => (
                  <div key={db.name} className="flex items-center justify-between border p-2">
                    <div className="font-mono text-sm">{db.name}</div>
                    <div className="flex items-center gap-2">
                      <span className="text-xs text-muted-foreground">
                        owner {db.owner || "app"}
                      </span>
                      <Button size="sm" variant="ghost" onClick={() => setDbs(dbs.filter((d) => d.name !== db.name))}>
                        <Trash2 className="size-4" />
                      </Button>
                    </div>
                  </div>
                ))
              )}
              <div className="flex gap-2">
                <Input value={newDb} onChange={(e) => setNewDb(e.target.value)} placeholder="orders" className="font-mono" />
                <Button variant="outline" onClick={addDb}>Add database</Button>
              </div>
            </div>
          )}

          {isSearch && (
            <div className="grid gap-2">
              <Label>Custom roles</Label>
              {rs.length === 0 ? (
                <p className="text-xs text-muted-foreground">
                  None. Built-in roles cover the common cases; add one to scope access to your own
                  index patterns.
                </p>
              ) : (
                rs.map((r) => (
                  <div key={r.name} className="flex items-center justify-between border p-2">
                    <div>
                      <div className="font-mono text-sm">{r.name}</div>
                      <div className="text-xs text-muted-foreground">
                        {(r.indexPatterns ?? []).join(", ")} · {(r.actions ?? []).join(", ")}
                      </div>
                    </div>
                    <Button size="sm" variant="ghost" onClick={() => setRs(rs.filter((x) => x.name !== r.name))}>
                      <Trash2 className="size-4" />
                    </Button>
                  </div>
                ))
              )}
              <div className="grid gap-2 border p-3">
                <div className="grid gap-2 sm:grid-cols-2">
                  <Input value={newRole} onChange={(e) => setNewRole(e.target.value)} placeholder="logs_reader" className="font-mono" />
                  <Input value={newRolePatterns} onChange={(e) => setNewRolePatterns(e.target.value)} placeholder="logs-*, app-*" className="font-mono" />
                </div>
                <div className="flex flex-wrap gap-2">
                  {OPENSEARCH_ACTIONS.map((a) => (
                    <Button
                      key={a}
                      size="sm"
                      variant={newRoleActions.includes(a) ? "default" : "outline"}
                      onClick={() =>
                        setNewRoleActions(
                          newRoleActions.includes(a)
                            ? newRoleActions.filter((v) => v !== a)
                            : [...newRoleActions, a],
                        )
                      }
                    >
                      {a}
                    </Button>
                  ))}
                </div>
                <Button variant="outline" onClick={addRole}>Add role</Button>
              </div>
            </div>
          )}

          <div className="grid gap-2">
            <Label>Users</Label>
            {us.length === 0 ? (
              <p className="text-xs text-muted-foreground">No users yet.</p>
            ) : (
              us.map((u) => (
                <div key={u.name} className="grid gap-2 border p-3">
                  <div className="flex items-center justify-between">
                    <div>
                      <div className="font-mono text-sm">{u.name}</div>
                      {u.login && u.login !== u.name ? (
                        <div className="text-xs text-muted-foreground">
                          logs in as <span className="font-mono">{u.login}</span>
                        </div>
                      ) : null}
                    </div>
                    <div className="flex items-center gap-2">
                      {existing.has(u.name) ? (
                        <Button size="sm" variant="outline" onClick={() => onRotate(u.name).catch((e: Error) => toast.error(e.message))}>
                          Rotate password
                        </Button>
                      ) : (
                        <span className="text-xs text-muted-foreground">new</span>
                      )}
                      <Button size="sm" variant="ghost" onClick={() => setUs(us.filter((x) => x.name !== u.name))}>
                        <Trash2 className="size-4" />
                      </Button>
                    </div>
                  </div>
                  {!usersOnly && (
                    <div className="flex flex-wrap gap-2">
                      {(isSearch ? [...OPENSEARCH_ROLES, ...rs.map((r) => r.name)] : dbs.map((d) => d.name)).map((value) => {
                        const key = isSearch ? "roles" : "databases"
                        const on = (u[key] ?? []).includes(value)
                        return (
                          <Button
                            key={value}
                            size="sm"
                            variant={on ? "default" : "outline"}
                            onClick={() => toggle(u, key, value)}
                          >
                            {value}
                          </Button>
                        )
                      })}
                      {!isSearch && dbs.length === 0 ? (
                        <span className="text-xs text-muted-foreground">Add a database to grant access.</span>
                      ) : null}
                    </div>
                  )}
                </div>
              ))
            )}
            <div className="flex gap-2">
              <Input value={newUser} onChange={(e) => setNewUser(e.target.value)} placeholder="alice" className="font-mono" />
              <Button variant="outline" onClick={addUser}>Add user</Button>
            </div>
          </div>

          {canBackupFirst && removesData ? (
            <BackupFirstToggle on={backupFirst} setOn={setBackupFirst} what="the change" />
          ) : null}
          {removesData && engine === "mariadb" ? (
            <p role="note" className="border p-3 text-sm">
              This deletes the data of {removed.join(", ")}.{" "}
              {backupsOn ? <>
                Last good backup: <LastGoodBackup db={database(resource)} />. <b>Back up, then remove</b> takes a new backup and
                removes nothing before it is completed. To get the data back, restore that backup into a new database, as long
                as it is kept and this database exists.
              </> : "This database has no backups. If you may need the data, make a dump first."}
            </p>
          ) : null}

          <p className="text-xs text-muted-foreground">
            {usersOnly
              ? "Removing a user here removes it on the instance. Passwords are stored only on the database cluster; rotate to get a new one."
              : engine === "postgresql"
                ? "Removing a database here drops it with its data. A user you remove cannot sign in any more, usually within a minute. What the user owns stays. Passwords are stored only on the database cluster; rotate to get a new one."
                : "Removing an entry here removes it on the database — for a database that also drops its data. Passwords are stored only on the database cluster; rotate to get a new one."}
          </p>
        </fieldset>
        {step && <p role="status" className="text-sm">{step}</p>}
        {refusal && <p role="alert" className="text-sm text-destructive">{refusal}</p>}

        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          {backUpBefore && <Button variant="outline" disabled={pending} onClick={() => void apply(false)}>Remove without a backup</Button>}
          <Button disabled={pending} onClick={() => void apply(backUpBefore)}>
            {step ? "Backing up…" : pending ? "Applying…" : backUpBefore ? "Back up, then remove" : "Apply"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// Shown once per newly created (or rotated) user — the only time these passwords exist
// outside the database cluster. Never written to the query cache.
function NewCredentialsDialog({ creds, onClose }: { creds: Record<string, string>; onClose: () => void }) {
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>New credentials</DialogTitle>
          <DialogDescription>
            Copy these now — they are shown once and are not stored anywhere you can read them
            back. Rotating a user issues a new password.
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-2 py-2">
          {Object.entries(creds).map(([user, password]) => (
            <div key={user} className="grid gap-1 border p-3">
              <div className="text-xs text-muted-foreground">{user}</div>
              <div className="flex gap-2">
                <Input readOnly className="font-mono text-xs" value={password} onFocus={(e) => e.currentTarget.select()} />
                <Button variant="outline" size="icon" aria-label={`Copy password for ${user}`} onClick={() => void copyText(password)}>
                  <Copy className="size-4" />
                </Button>
              </div>
            </div>
          ))}
        </div>
        <DialogFooter>
          <Button onClick={onClose}>Done</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

type ParamDef = {
  name: string
  kind: string
  help?: string
  min?: string
  max?: string
  enum?: string[]
  restart?: boolean
}
type LogEntry = { pod: string; container?: string; log?: string; error?: string }

// The opt-in safety backup offered before the two actions that can lose data. Deliberately NOT
// a promise that the change waits for the backup: gating on completion would let one stuck
// backup block every later change to the database. Continuous archiving is the real guarantee —
// recovery lands on the second before the change either way; the extra base backup just
// shortens the replay.
function BackupFirstToggle({
  on, setOn, what,
}: {
  on: boolean
  setOn: (v: boolean) => void
  what: string
}) {
  return (
    <div className="flex items-center justify-between border p-3">
      <div>
        <Label htmlFor="bf-toggle" className="text-sm font-medium">Take a backup first</Label>
        <div className="text-xs text-muted-foreground">
          Starts a backup alongside {what}. Recovery to any moment before this already works
          while backups are on; this just makes it faster.
        </div>
      </div>
      <Switch id="bf-toggle" checked={on} onCheckedChange={setOn} />
    </div>
  )
}
// What a "Restore this backup" click carries into the create form.
//
// Deliberately NOT a recovery time. Prefilling the backup's finish time looks right and loses
// data twice over: <input type="datetime-local"> has minute precision, so the instant is rounded
// DOWN — below the backup itself — and even at full precision it would throw away every write
// made after that backup, which continuous archiving still holds. Recovering with no target
// replays the archive to its end, i.e. the backup AND everything after it, which is what someone
// clicking Restore on a database that is still running wants. A specific point in time stays
// available as an explicit choice in the form.
//
// backupName is for mysql, which recovers by naming a backup object, and for mariadb, whose backups are files.
type InitialRestore = { sourceId: string; backupName?: string; snapshot?: RestoreSource | null }

// One definition row, matching the server detail page's layout.
function DbRow({ k, v, mono }: { k: string; v: ReactNode; mono?: boolean }) {
  return (
    <div className="grid gap-0.5">
      <dt className="text-xs text-muted-foreground">{k}</dt>
      <dd className={mono ? "font-mono text-xs break-all" : "text-sm"}>{v}</dd>
    </div>
  )
}

// The database's own log, read on demand from the engine pods' stdout and stored nowhere —
// the same posture as connection info. A PANEL rather than a dialog: reading a log is what
// someone does while looking at everything else, not a modal errand.
function LogsPanel({
  pid, scope, resourceId,
}: {
  pid: string
  scope: CloudScope | undefined
  resourceId: string
}) {
  const [lines, setLines] = useState("200")
  const logs = useMutation({
    mutationFn: (n: number) =>
      apiFetch<{ result?: LogEntry[] }>(`/project/${pid}/cloud/${resourceId}/action`, {
        method: "POST",
        body: { action: "GET_LOGS", data: { lines: n } },
        cloud: scope,
      }),
    onError: (e: Error) => toast.error(e.message),
  })
  const entries = logs.data?.result ?? []
  useEffect(() => {
    logs.mutate(200)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  return (
    <Card>
      <CardHeader><CardTitle className="text-base">Logs</CardTitle></CardHeader>
      <CardContent>
        <div className="grid gap-3">
          <p className="text-xs text-muted-foreground">
            The database engine's own log, newest lines last. One block per instance.
          </p>
          <div className="flex items-center gap-2">
            <Label htmlFor="lg-lines" className="text-xs">Lines</Label>
            <Input id="lg-lines" className="w-28" value={lines} onChange={(e) => setLines(e.target.value)} inputMode="numeric" />
            <Button size="sm" variant="outline" onClick={() => logs.mutate(Number(lines) || 200)} disabled={logs.isPending}>
              {logs.isPending ? "Loading…" : "Refresh"}
            </Button>
          </div>
          {entries.length === 0 && !logs.isPending ? (
            <p className="text-xs text-muted-foreground">No log output yet.</p>
          ) : null}
          {entries.map((e) => (
            <div key={e.pod} className="grid gap-1">
              <div className="font-mono text-xs text-muted-foreground">{e.pod}</div>
              <pre className="max-h-96 overflow-auto border bg-muted/40 p-3 text-xs leading-relaxed whitespace-pre-wrap">
                {e.error ? `— ${e.error}` : e.log || "(empty)"}
              </pre>
            </div>
          ))}
        </div>
      </CardContent>
    </Card>
  )
}

// Runtime configuration — the managed-database equivalent of an RDS parameter group. The
// catalog comes from the server, so the form can never offer a setting the allowlist rejects,
// and each row says up front whether changing it restarts the database.
function ParametersDialog({
  defs, oneInstance, neverRestarts, current, onClose, onSubmit,
}: {
  defs: ParamDef[]
  oneInstance?: string // ONE_INSTANCE, for a database that has one
  neverRestarts: boolean
  current: Record<string, string>
  onClose: () => void
  onSubmit: (params: Record<string, string>) => Promise<void>
}) {
  const [vals, setVals] = useState<Record<string, string>>(current)
  const [pending, setPending] = useState(false)
  const set = (name: string, v: string) => setVals({ ...vals, [name]: v })
  const clear = (name: string) => {
    const next = { ...vals }
    delete next[name]
    setVals(next)
  }
  const changed = defs.filter((d) => (vals[d.name] ?? "") !== (current[d.name] ?? ""))
  const willRestart = changed.some((d) => d.restart)

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()} hasDraft={changed.length > 0}>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle>Configuration</DialogTitle>
          <DialogDescription>
            Engine settings for this database. Anything left empty uses the engine default.
            Settings marked <span className="font-medium">restart</span>{" "}
            {oneInstance ? `need one. ${oneInstance}` : "roll the instances when they change; the rest apply in place."}
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-3 py-2">
          {defs.map((d) => (
            <div key={d.name} className="grid gap-1 border p-3">
              <div className="flex items-center justify-between gap-3">
                <Label htmlFor={`p-${d.name}`} className="font-mono text-sm">{d.name}</Label>
                <div className="flex items-center gap-2">
                  {d.restart ? <Badge variant="outline">restart</Badge> : null}
                  {vals[d.name] !== undefined ? (
                    <Button size="sm" variant="ghost" onClick={() => clear(d.name)}>Reset</Button>
                  ) : null}
                </div>
              </div>
              {d.enum ? (
                <Select value={vals[d.name] ?? ""} onValueChange={(v) => set(d.name, v)}>
                  <SelectTrigger id={`p-${d.name}`}><SelectValue placeholder="engine default" /></SelectTrigger>
                  <SelectContent>
                    {d.enum.map((v) => <SelectItem key={v} value={v}>{v}</SelectItem>)}
                  </SelectContent>
                </Select>
              ) : (
                <Input
                  id={`p-${d.name}`}
                  className="font-mono"
                  value={vals[d.name] ?? ""}
                  onChange={(e) => set(d.name, e.target.value)}
                  placeholder={d.min && d.max ? `engine default · ${d.min}–${d.max}` : "engine default"}
                />
              )}
              {d.help ? <p className="text-xs text-muted-foreground">{d.help}</p> : null}
            </div>
          ))}
        </div>
        <DialogFooter>
          {willRestart && !neverRestarts ? (
            <span className="mr-auto text-xs text-muted-foreground">
              These changes restart the database.
            </span>
          ) : null}
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button
            disabled={pending}
            onClick={() => {
              setPending(true)
              const clean: Record<string, string> = {}
              for (const [k, v] of Object.entries(vals)) if (v.trim() !== "") clean[k] = v.trim()
              onSubmit(clean)
                .catch((e: Error) => toast.error(e.message))
                .finally(() => setPending(false))
            }}
          >
            {pending ? "Applying…" : "Apply"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// OpenSearch only — index retention (ISM), narrowed to the shape customers ask for. The whole
// list is sent every time, so removing a row removes the policy.
function IndexPoliciesDialog({
  policies, onClose, onSubmit,
}: {
  policies: IndexPolicy[]
  onClose: () => void
  onSubmit: (policies: IndexPolicy[]) => Promise<void>
}) {
  const [ps, setPs] = useState<IndexPolicy[]>(policies)
  const [name, setName] = useState("")
  const [patterns, setPatterns] = useState("")
  const [keepDays, setKeepDays] = useState("30")
  const [rolloverGiB, setRolloverGiB] = useState("")
  const [rolloverDays, setRolloverDays] = useState("")
  const [pending, setPending] = useState(false)

  const add = () => {
    const n = name.trim()
    const pats = patterns.split(",").map((v) => v.trim()).filter(Boolean)
    const keep = Number(keepDays)
    const rgb = Number(rolloverGiB) || 0
    const rdays = Number(rolloverDays) || 0
    if (!IDENT_RE.test(n)) return toast.error("Use lower-case letters, digits and underscores; start with a letter")
    if (ps.some((p) => p.name === n)) return toast.error(`${n} already exists`)
    if (pats.length === 0) return toast.error("At least one index pattern is required")
    if (!Number.isInteger(keep) || keep < 1 || keep > 3650) return toast.error("Keep for must be 1–3650 days")
    if (rdays && rdays >= keep) return toast.error("Roll over age must be less than the keep period")
    setPs([...ps, {
      name: n,
      indexPatterns: pats,
      deleteAfterDays: keep,
      ...(rgb ? { rolloverGiB: rgb } : {}),
      ...(rdays ? { rolloverDays: rdays } : {}),
    }])
    setName("")
    setPatterns("")
  }

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()} hasDraft={ps.length !== policies.length}>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>Index policies</DialogTitle>
          <DialogDescription>
            Retention for indices matching a pattern: keep them for a period, then delete them.
            Optionally roll the write index over first, so the deletion falls on whole indices
            instead of documents. Applies to existing indices as well as new ones.
          </DialogDescription>
        </DialogHeader>

        <div className="grid gap-4 py-2">
          {ps.length === 0 ? (
            <p className="text-xs text-muted-foreground">No policies yet — indices are kept forever.</p>
          ) : (
            ps.map((p) => (
              <div key={p.name} className="flex items-center justify-between border p-3">
                <div>
                  <div className="font-mono text-sm">{p.name}</div>
                  <div className="text-xs text-muted-foreground">
                    {(p.indexPatterns ?? []).join(", ")} · keep {p.deleteAfterDays}d
                    {p.rolloverGiB ? ` · roll at ${p.rolloverGiB} GiB` : ""}
                    {p.rolloverDays ? ` · roll at ${p.rolloverDays}d` : ""}
                  </div>
                </div>
                <Button size="sm" variant="ghost" onClick={() => setPs(ps.filter((x) => x.name !== p.name))}>
                  <Trash2 className="size-4" />
                </Button>
              </div>
            ))
          )}

          <div className="grid gap-2 border p-3">
            <div className="grid gap-2 sm:grid-cols-2">
              <div className="grid gap-1">
                <Label htmlFor="ip-name" className="text-xs">Name</Label>
                <Input id="ip-name" value={name} onChange={(e) => setName(e.target.value)} placeholder="logs30" className="font-mono" />
              </div>
              <div className="grid gap-1">
                <Label htmlFor="ip-pat" className="text-xs">Index patterns</Label>
                <Input id="ip-pat" value={patterns} onChange={(e) => setPatterns(e.target.value)} placeholder="logs-*, app-*" className="font-mono" />
              </div>
            </div>
            <div className="grid gap-2 sm:grid-cols-3">
              <div className="grid gap-1">
                <Label htmlFor="ip-keep" className="text-xs">Keep for (days)</Label>
                <Input id="ip-keep" value={keepDays} onChange={(e) => setKeepDays(e.target.value)} inputMode="numeric" />
              </div>
              <div className="grid gap-1">
                <Label htmlFor="ip-rgb" className="text-xs">Roll over at (GiB)</Label>
                <Input id="ip-rgb" value={rolloverGiB} onChange={(e) => setRolloverGiB(e.target.value)} inputMode="numeric" placeholder="optional" />
              </div>
              <div className="grid gap-1">
                <Label htmlFor="ip-rd" className="text-xs">Roll over at (days)</Label>
                <Input id="ip-rd" value={rolloverDays} onChange={(e) => setRolloverDays(e.target.value)} inputMode="numeric" placeholder="optional" />
              </div>
            </div>
            <Button variant="outline" onClick={add}>Add policy</Button>
          </div>

          <p className="text-xs text-muted-foreground">
            Deletion is permanent and runs unattended — check the patterns before applying.
          </p>
        </div>

        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button
            disabled={pending}
            onClick={() => {
              setPending(true)
              onSubmit(ps)
                .catch((e: Error) => toast.error(e.message))
                .finally(() => setPending(false))
            }}
          >
            {pending ? "Applying…" : "Apply"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// OpenSearch only — bring-your-own domain + certificate (SET_CUSTOM_DOMAIN). No ACME: the
// customer certifies their own name and points DNS at the endpoint themselves. Submitting an
// empty domain removes the custom domain.
function CustomDomainDialog({
  onClose, onSubmit,
}: {
  onClose: () => void
  onSubmit: (data: { domain: string; certPem?: string; keyPem?: string; caPem?: string }) => Promise<void>
}) {
  const [domain, setDomain] = useState("")
  const [certPem, setCertPem] = useState("")
  const [keyPem, setKeyPem] = useState("")
  const [caPem, setCaPem] = useState("")
  const [pending, setPending] = useState(false)
  const removing = domain.trim() === ""
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Custom domain</DialogTitle>
          <DialogDescription>
            Serve the OpenSearch API and Dashboards on your own domain with your own TLS
            certificate. Point your DNS at the endpoint (an A record to the endpoint IP). Submit with an empty domain to remove.
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-4 py-2">
          <div className="grid gap-2">
            <Label htmlFor="cd-domain">Domain</Label>
            <Input id="cd-domain" className="font-mono" value={domain} onChange={(e) => setDomain(e.target.value)} placeholder="search.example.com" />
          </div>
          <div className="grid gap-2">
            <Label htmlFor="cd-cert">Certificate (PEM, full chain)</Label>
            <Textarea id="cd-cert" className="min-h-24 font-mono text-xs" value={certPem} onChange={(e) => setCertPem(e.target.value)} placeholder={"-----BEGIN CERTIFICATE-----"} />
          </div>
          <div className="grid gap-2">
            <Label htmlFor="cd-key">Private key (PEM)</Label>
            <Textarea id="cd-key" className="min-h-24 font-mono text-xs" value={keyPem} onChange={(e) => setKeyPem(e.target.value)} placeholder={"-----BEGIN PRIVATE KEY-----"} />
          </div>
          <div className="grid gap-2">
            <Label htmlFor="cd-ca">CA chain (PEM, optional)</Label>
            <Textarea id="cd-ca" className="min-h-16 font-mono text-xs" value={caPem} onChange={(e) => setCaPem(e.target.value)} placeholder={"-----BEGIN CERTIFICATE-----"} />
          </div>
          <p className="text-xs text-muted-foreground">
            The key is stored only on the database cluster, never in the platform. Rotate by
            submitting the same domain with a new certificate.
          </p>
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button
            variant={removing ? "destructive" : "default"}
            disabled={pending || (!removing && (!certPem.trim() || !keyPem.trim()))}
            onClick={() => {
              setPending(true)
              const data = removing
                ? { domain: "" }
                : { domain: domain.trim(), certPem: certPem.trim(), keyPem: keyPem.trim(), ...(caPem.trim() ? { caPem: caPem.trim() } : {}) }
              onSubmit(data)
                .catch((e: Error) => toast.error(e.message))
                .finally(() => setPending(false))
            }}
          >
            {pending ? "Applying…" : removing ? "Remove domain" : "Apply"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// OpenSearch only — writes the Dashboards OIDC SSO block (SET_SSO). Submitting all fields
// empty disables SSO; the server validates the rest.
function SsoDialog({
  onClose, onSubmit,
}: {
  onClose: () => void
  onSubmit: (data: {
    connectUrl: string; clientId: string; scope: string; baseRedirectUrl: string; logoutUrl: string
  }) => Promise<void>
}) {
  const [connectUrl, setConnectUrl] = useState("")
  const [clientId, setClientId] = useState("")
  const [scope, setScope] = useState("openid profile email")
  const [baseRedirectUrl, setBaseRedirectUrl] = useState("")
  const [logoutUrl, setLogoutUrl] = useState("")
  const [pending, setPending] = useState(false)
  const fields = [
    { id: "sso-connect", label: "OIDC discovery URL", value: connectUrl, set: setConnectUrl, placeholder: "https://idp.example.com/realms/main/.well-known/openid-configuration" },
    { id: "sso-client", label: "Client ID", value: clientId, set: setClientId, placeholder: "opensearch-dashboards" },
    { id: "sso-scope", label: "Scope", value: scope, set: setScope, placeholder: "openid profile email" },
    { id: "sso-redirect", label: "Base redirect URL", value: baseRedirectUrl, set: setBaseRedirectUrl, placeholder: "https://dashboards.example.com" },
    { id: "sso-logout", label: "Logout URL", value: logoutUrl, set: setLogoutUrl, placeholder: "https://idp.example.com/logout" },
  ]
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Configure SSO</DialogTitle>
          <DialogDescription>
            OpenID Connect single sign-on for OpenSearch Dashboards. Submit with all fields empty
            to disable SSO.
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-4 py-2">
          {fields.map((f) => (
            <div key={f.id} className="grid gap-2">
              <Label htmlFor={f.id}>{f.label}</Label>
              <Input id={f.id} value={f.value} onChange={(e) => f.set(e.target.value)} placeholder={f.placeholder} />
            </div>
          ))}
          <p className="text-xs text-muted-foreground">
            Register a PUBLIC OIDC client (PKCE) in your identity provider — no client secret is
            stored.
          </p>
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button
            onClick={() => {
              setPending(true)
              onSubmit({ connectUrl: connectUrl.trim(), clientId: clientId.trim(), scope: scope.trim(), baseRedirectUrl: baseRedirectUrl.trim(), logoutUrl: logoutUrl.trim() })
                .catch((e: Error) => toast.error(e.message))
                .finally(() => setPending(false))
            }}
            disabled={pending}
          >
            {pending ? "Applying…" : "Apply"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
