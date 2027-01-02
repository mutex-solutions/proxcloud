import { useInfiniteQuery, useQueries, useQuery, useQueryClient } from "@tanstack/react-query"
import { createContext, useCallback, useContext, useEffect, useLayoutEffect, useRef, type ReactNode } from "react"
import { unstable_usePrompt as usePrompt, useLocation, useNavigate, useParams } from "react-router-dom"
import { toast } from "sonner"
import { holds, useOrg } from "@/pages/org/useOrg"
import { ApiError, apiFetch, apiFetchEnvelope, apiFetchRaw, refused, retryUnlessRefused, type CloudScope } from "./api"
import { useAuth } from "./auth"
import type {
  Bill, BillingSummary, CloudResource, CostInfo, GpuCapacityUsage, Location, Project, ProjectCostResponse, ProjectQuotaUsage,
  ProjectService, SharedServer,
} from "./types"
import { isObjectProvider } from "./types"

// Pending for the first answer only. A query that failed is pending again when a page that reads it mounts: a gate that waits
// for that takes the page away, and putting the page back asks once more, without end.
export const unanswered = (query: { isPending: boolean; errorUpdateCount: number }) => query.isPending && !query.errorUpdateCount

export function useProjects(options: { retryOnMount?: boolean } = {}) {
  return useQuery({
    ...options,
    queryKey: ["projects"],
    queryFn: () => apiFetch<Project[]>("/project"),
  })
}

export function useProject(pid?: string) {
  const projects = useProjects()
  return { ...projects, project: projects.data?.find((p) => p.id === pid) }
}

// Current project id from the /p/:pid/* route.
export function useProjectId(): string {
  const { pid } = useParams()
  return pid ?? ""
}

// Only the pages with a switch get a context. Other pages and older APIs keep their original queries and scope.
export type Place = Location & { location: string }
export const LocationContext = createContext<{
  current: Place
  choices: Place[]
  byService: Map<string, Place>
  search: string
  select: (id: string) => void
  registerDraft: () => () => void
} | undefined>(undefined)

export function locationName(place: Place) {
  return place.displayName || place.name || place.region || place.location
}

// A page stays visible for existing rows even after the provider stopped offering new ones.
export function useCanCreate(type: string) {
  const pid = useProjectId()
  const manage = useCloudRight(pid, "manage")
  // Check the provider that receives the request, even without a location switch.
  return !!useCloudProvider(pid)?.resourceTypes?.includes(type) && manage
}

// Radix controls outside a native form report changes through their own callbacks, not a bubbling change event.
export const DialogEdit = createContext<(() => void) | undefined>(undefined)

// Set by WhileAllowed: the controls of the dialogs inside are off while `shut`, and `why` is shown under them.
export const DialogGate = createContext<{ shut: boolean; why: ReactNode } | undefined>(undefined)

export function useDialogChange<T>(onChange?: (value: T) => void) {
  const edit = useContext(DialogEdit)
  return edit && onChange ? (value: T) => { edit(); onChange(value) } : onChange
}

export function useLocationForm(changed: boolean) {
  const registerDraft = useContext(LocationContext)?.registerDraft
  // Back can arrive before a state update has re-registered the router's blocker.
  useLayoutEffect(() => {
    if (changed) return registerDraft?.()
  }, [registerDraft, changed])
}

// Remember a project's last choice across visits, but never let another tab move an open form. A link wins over both.
export function useLocationSwitch(pid: string, base?: string, rowId?: string, type?: string) {
  const { data, isPending } = useLocations(pid)
  const qc = useQueryClient()
  const navigate = useNavigate()
  const { pathname, search, hash } = useLocation()
  // A dialog can open over an edited page. Closing it must not clear the page's draft.
  const drafts = useRef(0)
  const registerDraft = useCallback(() => {
    drafts.current++
    return () => { drafts.current-- }
  }, [])
  const places = new Map<string, Place>()
  for (const entry of data ?? []) {
    if (entry.location && (!places.has(entry.location) || entry.serviceId === entry.location)) {
      places.set(entry.location, { ...entry, location: entry.location })
    }
  }
  // Search also starts on pages without a switch. Resolve its hits just like a direct link, never by region name.
  const byService = new Map<string, Place>()
  if (places.size > 1) {
    for (const entry of data ?? []) {
      const place = entry.location && places.get(entry.location)
      if (place && entry.serviceId) byService.set(entry.serviceId, place)
    }
  }
  const active = !!base && places.size > 1
  // Load the row before its page starts asking for features, sizes or networks. The page reuses this query.
  const row = useCloudResource(pid, active ? rowId : undefined)
  const query = new URLSearchParams(search)
  // Load balancers link by cluster external ID. Older backup links also have only an external ID, not a location.
  // Resolve those across the project before mounting the scoped page. Never pick the first of two matches.
  const oldRestore = active && type === "DATABASE_CLUSTER" && !rowId && !query.has("location") && query.get("restore")
  const externalId = oldRestore || (active && type === "KUBERNETES_CLUSTER" && row.error instanceof ApiError && row.error.status === 404 && rowId)
  const lookup = useCloudList(externalId ? pid : "", type ?? "")
  const matches = lookup.data?.filter((r) => r.externalId === externalId)
  const target = row.data ?? (matches?.length === 1 ? matches[0] : undefined)
  const service = target?.serviceId
  // A closed managed provider can disappear from resource-types while its rows still belong to just one list.
  // Reuse the pages' list keys. Disabled or detached providers appear everywhere: keep the requested location.
  const missing = active && (type === "KUBERNETES_CLUSTER" || type === "DATABASE_CLUSTER") &&
    service && !data?.some((entry) => entry.serviceId === service)
  const candidates = missing ? [...places.keys()] : []
  const lists = useQueries({ queries: candidates.map((at) => {
    const location = `&location=${encodeURIComponent(at)}`
    return {
      queryKey: ["cloud", pid, type, location],
      queryFn: () => apiFetch<CloudResource[]>(`/project/${pid}/resource?type=${type}${location}`, { method: "POST" }),
    }
  }) })
  const found = candidates.filter((_, i) => lists[i].data?.some((r) => r.id === target?.id))
  const own = byService.get(service ?? "")?.location ?? (found.length === 1 ? found[0] : undefined)
  const locationKey = `project-location:${pid}`
  let remembered = ""
  if (active) {
    try { remembered = sessionStorage.getItem(locationKey) || localStorage.getItem(locationKey) || "" } catch { /* storage disabled */ }
  }
  const first = data?.find((entry) => entry.provider === "proxmox" && entry.location)?.location
  const requested = places.get(query.get("location") ?? "") ?? places.get(remembered) ?? places.get(first ?? "") ?? places.values().next().value
  const current = active ? places.get(own ?? "") ?? requested : undefined
  const id = current?.location
  const pending = active && ((!!rowId && row.isLoading) || lookup.isLoading || lists.some((list) => list.isLoading))
  const movedTo = own && requested && own !== requested.location && current ? locationName(current) : undefined
  useEffect(() => {
    if (!id || pending) return
    try {
      sessionStorage.setItem(locationKey, id)
      localStorage.setItem(locationKey, id)
    } catch { /* the URL still works */ }
    const params = new URLSearchParams(search)
    if (params.get("location") === id) return
    if (movedTo) toast.info(`Switched to ${movedTo}`)
    params.set("location", id)
    navigate({ pathname, search: params.toString(), hash }, { replace: true })
  }, [id, pending, locationKey, pathname, search, hash, movedTo, navigate])

  // Block the navigation itself, including Back and Forward, before the keyed page loses its draft.
  usePrompt({
    message: "Discard your changes and switch location?",
    when: ({ nextLocation }) => {
      const next = new URLSearchParams(nextLocation.search).get("location")
      return drafts.current > 0 && !!id && !!next && next !== id && places.has(next)
    },
  })
  const choices = [...places.values()].sort((a, b) => (a.order ?? 0) - (b.order ?? 0) ||
    locationName(a).localeCompare(locationName(b)) || a.location.localeCompare(b.location))
  const select = (next: string) => {
    if (next === id) return
    // A create or delete since the last visit also changed the counts shown in the new location.
    void qc.invalidateQueries({ queryKey: ["locations", pid] })
    // A detail link belongs to its row: leave it for the list in the new location.
    // Replace the old form in the same update as the URL, before it can take more input.
    navigate({ pathname: rowId ? base : pathname, search: `?location=${encodeURIComponent(next)}` }, { flushSync: true })
  }
  return {
    // Write the resolved location before the database page consumes the restore parameters.
    pending: pending || !!oldRestore,
    searchPlaces: isPending ? undefined : byService,
    selection: current && { current, choices, byService, select, registerDraft, search: `?location=${encodeURIComponent(current.location)}` },
  }
}

// The hint of an empty page whose kind of resource no attached provider makes: a project gets no provider by itself that the
// site added after it.
export const NO_PROVIDER_HINT = "This project has no provider for this yet. Ask your platform operator to attach one."

// Locations (one per attached cloud service × region) — the cloud-call scope
// (x-service-id / x-region-id headers) comes from here.
export function useLocations(pid: string, { all, ...options }: { all?: boolean; retryOnMount?: boolean } = {}) {
  const at = useContext(LocationContext)?.current.location
  return useQuery({
    queryKey: ["locations", pid],
    select: (rows) => !all && at ? rows.filter((row) => !row.location || row.location === at) : rows,
    queryFn: () => apiFetch<Location[]>(`/project/${pid}/resource-types`),
    enabled: !!pid,
    ...options,
  })
}

function useCloudProvider(pid: string) {
  // A registry now appears in resource-types. It must not become the default on a storage-only project.
  const data = useLocations(pid).data?.filter((entry) => entry.provider !== "registry")
  // Generic compute/network/storage pages need a compute (Proxmox) scope. A project can
  // also attach an object store (buckets only), Kamaji (managed Kubernetes control planes) or
  // DBaaS (managed databases), and any may appear first — skip them all, mirroring the
  // backend's resolveServiceID.
  const at = useContext(LocationContext)?.current.location
  return at
    ? data?.find((entry) => entry.serviceId === at)
    // A DNS or file storage provider can stand first too, and it takes no server, network or volume.
    : data?.find((candidate) => candidate.provider === "proxmox") ?? data?.find((candidate) => !isObjectProvider(candidate.provider) && candidate.provider !== "kamaji" && candidate.provider !== "dbaas" && candidate.provider !== "sandbox") ?? data?.[0]
}

export function useCloudScope(pid: string): CloudScope | undefined {
  const loc = useCloudProvider(pid)
  if (!loc?.serviceId || !loc?.region) return undefined
  return { serviceId: loc.serviceId, region: loc.region }
}

// The scope of one provider's location (a row's serviceId); the project's default one when it is not known.
export function useServiceScope(pid: string, serviceId?: string): CloudScope | undefined {
  const fallback = useCloudScope(pid)
  const own = useLocations(pid).data?.find((location) => !!serviceId && location.serviceId === serviceId)
  return own?.serviceId && own.region ? { serviceId: own.serviceId, region: own.region } : fallback
}

// Every Proxmox cluster numbers its VMs from 100, so a VM number (externalId, vmid) only means something between rows
// of one provider. A row without a serviceId counts as any provider's.
export function sameService(a?: { serviceId?: string }, b?: { serviceId?: string }): boolean {
  return !a?.serviceId || !b?.serviceId || a.serviceId === b.serviceId
}

// Live quota usage for the selected compute service/region. The response can
// be partial (with warnings), so callers should render each metric defensively.
export function useProjectQuota(pid: string, scope: CloudScope | undefined) {
  return useQuery({
    queryKey: ["project-quota", pid, scope?.serviceId, scope?.region],
    queryFn: () =>
      apiFetch<ProjectQuotaUsage>(`/project/${pid}/quota-usage`, { cloud: scope }),
    enabled: !!pid && !!scope,
    staleTime: 30_000,
  })
}

// Region GPU capacity (available/total per model) — only fetched when the project has it enabled.
export function useProjectGpuCapacity(pid: string, scope: CloudScope | undefined, enabled: boolean) {
  return useQuery({
    queryKey: ["project-gpu-capacity", pid, scope?.serviceId, scope?.region],
    queryFn: () =>
      apiFetch<GpuCapacityUsage>(`/project/${pid}/gpu-capacity`, { cloud: scope }),
    enabled: enabled && !!pid && !!scope,
    staleTime: 30_000,
  })
}

// Keep the old query keys intact as prefixes, and shared SSH keys out of the location filter.
export function useListLocation(type: string, compute?: CloudScope | "all") {
  const at = useContext(LocationContext)?.current.location
  return at && type !== "KEYPAIR" && compute !== "all" ? `&location=${encodeURIComponent(compute?.serviceId ?? at)}` : ""
}

// Cached cloud-resource list by type (POST /project/{pid}/resource?type=X).
export function useCloudList(pid: string, type: string, extraQuery = "", refetchInterval: number | false = false, compute?: CloudScope | "all") {
  const fallback = useCloudScope(pid)
  const scope = compute === "all" ? undefined : compute ?? fallback
  const location = useListLocation(type, compute)
  return useQuery({
    queryKey: ["cloud", pid, type, extraQuery, ...(location ? [location] : [])],
    queryFn: () =>
      apiFetch<CloudResource[]>(`/project/${pid}/resource?type=${type}${extraQuery}${location}`, {
        method: "POST",
        cloud: scope,
      }),
    enabled: !!pid,
    refetchInterval,
  })
}

// Keyset-paged cloud-resource list (POST /project/{pid}/resource?type=X) — the BE-paged
// twin of useCloudList for the big fleet lists (servers, volumes, …). "Load more" via
// paging.nextMarker. Use useCloudList (full) for secondary lookup lists a page joins against.
export function useCloudCursorList(pid: string, type: string, extraQuery = "", pollWhile?: (r: CloudResource) => boolean) {
  const scope = useCloudScope(pid)
  const location = useListLocation(type)
  return useCursorList<CloudResource>(
    ["cloud", pid, type, extraQuery],
    `/project/${pid}/resource?type=${type}${extraQuery}${location}`,
    { method: "POST", cloud: scope, location, enabled: !!pid, pollWhile },
  )
}

export function useCloudResource(pid: string, resourceId?: string, pollWhile?: (r: CloudResource) => boolean) {
  const scope = useCloudScope(pid)
  return useQuery({
    queryKey: ["cloud-resource", pid, resourceId],
    queryFn: () => apiFetch<CloudResource>(`/project/${pid}/cloud/${resourceId}`, { cloud: scope }),
    enabled: !!pid && !!resourceId,
    // A 404 ends it: the resource is gone, and the next failure would hide that behind the data still in the cache.
    refetchInterval: (q) => {
      const gone = q.state.error instanceof ApiError && q.state.error.status === 404
      return pollWhile && q.state.data && pollWhile(q.state.data) && !gone ? 5000 : false
    },
  })
}

export function useNetworkServers(pid: string, resourceId: string | undefined, scope: CloudScope | undefined) {
  return useQuery({
    queryKey: ["network-servers", pid, resourceId, scope?.serviceId],
    queryFn: () => apiFetch<{ result: CloudResource[] }>(`/project/${pid}/cloud/${resourceId}/action`, {
      method: "POST", body: { action: "GET_SERVERS" }, cloud: scope,
    }),
    enabled: !!pid && !!resourceId && !!scope,
  })
}

export function useCostInfo(pid: string) {
  return useQuery({
    queryKey: ["cost-info", pid],
    queryFn: () => apiFetch<ProjectCostResponse>(`/project/${pid}/cost-info`),
    enabled: !!pid,
  })
}

// Org-wide billing overview (profile aggregate + per-project breakdown) for the org billing
// dashboard. `bp` = the org's billing-profile id (from useBillingSummary().id).
export type OrgCostInfo = {
  billingProfileCostInfo?: CostInfo
  projects?: Record<string, CostInfo>
  currency?: string
}
export function useOrgCostInfo(bp?: string) {
  return useQuery({
    queryKey: ["org-cost-info", bp],
    queryFn: () => apiFetch<OrgCostInfo>(`/bill/${bp}/cost-info`),
    enabled: !!bp,
  })
}

export function useBillingSummary(pid: string) {
  return useQuery({
    queryKey: ["billing-summary", pid],
    queryFn: () => apiFetch<BillingSummary>(`/project/${pid}/billing`),
    enabled: !!pid,
    retry: retryUnlessRefused,
  })
}

/** Another organization pays for the project, and the caller may not read its billing profile. */
export const paidElsewhere = (summary?: BillingSummary) => !!summary && summary.hasBillingDetails === undefined

// Balances and payment actions are for somebody whose last answer was the whole summary.
export const seesBilling = (q: { isSuccess: boolean; data?: BillingSummary }) => q.isSuccess && !paidElsewhere(q.data)

// A project that is not there for this person is a 404, and so is a payer that is not there for the project. Only the
// text tells them apart; a text that is not known counts as the first.
export const noPayer = (e: unknown) => e instanceof ApiError && e.status === 404 && e.message === "Billing profile not found"
export const billingHidden = (e: unknown) => refused(e) && !noPayer(e)

// Curated flavor categories (admin-configured "hardware" groups). The create-server flavor picker
// shows only flavors that belong to a category, grouped by it — uncategorized flavors are hidden.
export type FlavorCategory = {
  id: string
  name: string
  orderNumber?: number
  bareMetal?: boolean
  flavors?: Array<{ flavorName?: string }>
}
export function useFlavorCategories() {
  return useQuery({
    queryKey: ["flavor-categories"],
    queryFn: () => apiFetch<FlavorCategory[]>("/flavor-categories"),
  })
}

// Curated image groups + categories. Each enabled group offers named images under a category;
// the create-server image picker shows only offered images (matched to the location's templates by name).
export type ImageGroup = {
  id: string
  name: string
  categoryId?: string
  enabled?: boolean
  orderNumber?: number
  images?: Array<{ name?: string; version?: string; orderNumber?: number }>
}
export type ImageGrouping = {
  imageGroups?: ImageGroup[]
  imageCategories?: Array<{ id: string; name: string }>
}
export function useImageGroups() {
  return useQuery({
    queryKey: ["image-groups"],
    queryFn: () => apiFetch<ImageGrouping>("/groups/images"),
  })
}

// Disabled providers have no creation offering, but still own their project templates.
export function disabledSandboxProvider(services: ProjectService[] | undefined, at?: string) {
  return services?.find((s) => s.sandboxE2B && s.status === "DISABLED" && (!at || !s.location || s.location === at))
}

export function useProjectServices(pid: string) {
  return useQuery({
    queryKey: ["project-services", pid],
    queryFn: () => apiFetch<ProjectService[]>(`/project/${pid}/service`),
    enabled: !!pid,
  })
}

// The site's firewall as the services sync last read it (firewallEnforced on the compute service of
// GET /project/{id}/service). Off: no security group rule and no outbound filter of a server is applied. Nothing is
// refused for it but setting a server to deny; the reason stays with the operator.
export function useFirewallNotEnforcing(pid: string): { at?: string } | undefined {
  const scope = useCloudScope(pid)
  const { data } = useProjectServices(pid)
  const state = data?.find((s) => s.id === scope?.serviceId)?.firewallEnforced
  return state && !state.ok ? { at: state.at } : undefined
}

// An absent service may still have rows. hiddenServices is the operator's site-wide override.
export type UIMenu = {
  items?: Record<string, { enabled?: boolean; newMenuItem?: boolean }>
  hiddenServices?: string[]
  retainedRegistryTokens?: boolean
  codingTasks?: boolean
}

// Optional actions a provider's backend serves (/init features, keyed by service id; see
// cloudFeatures in internal/platform/project/clientcloud.go). An action whose flag is
// absent is hidden — the backend would reject it.
export type CloudFeature =
  | "runnerPreview"
  | "serverSnapshots"
  | "volumeRetype"
  | "serverRebuild"
  | "serverRescue"
  | "serverPassword"
  | "userData"
  | "createDataVolumes"
  | "ports"
  | "subnets"
  | "customerGateway"
  | "networkPeering"
  | "serverEvents"
  | "consoleLog"
  | "volumeSnapshots"
  | "serverDiskSnapshots"
  | "serverBackups"
  | "serverBackupCreate"
  | "imageImport"
  | "serverImport"
  | "spreadGroups"
  | "publicIp"

export function useUIMenu(pid: string) {
  return useQuery({
    queryKey: ["ui-menu", pid],
    queryFn: () =>
      // version: absent when the operator hides it (System -> Platform in the admin console).
      // projectMetrics: only when the operator lets customers scrape project metrics.
      // access: what the operator has switched on. Absent in an older API: off.
      apiFetch<{
        id: string; menu?: UIMenu; features?: Record<string, CloudFeature[]>; version?: string; projectMetrics?: boolean
        access?: { grants: boolean; workloadIdentity: boolean }; currentUserPermissions?: string[]
      }>(`/init/${pid}`),
    enabled: !!pid,
    staleTime: 60_000,
  })
}

// Whether the person may read, change, or see the credentials of the project's cloud resources. The API decides; this only
// hides what it would refuse. No while /init is on its way or its last answer failed, also when an earlier one is kept. An API before 0.20 does not say it there: then it is
// read off the roles, which know nothing of access that was given to a person or a group.
export function useCloudRight(pid: string, right: "read" | "manage" | "api_access"): boolean {
  const sub = useAuth().user?.profile.sub
  const { data: init, isSuccess } = useUIMenu(pid)
  const { project } = useProject(pid)
  const { org } = useOrg(pid)
  if (!isSuccess) return false
  const key = `project:cloud_resource:${right}`
  if (init.currentUserPermissions) return init.currentUserPermissions.includes(key)
  return !!project?.memberships?.some((m) => m.sub === sub && m.role === "OWNER") || holds(org?.currentUserPermissions, key)
}

// The servers somebody was given access to one by one, outside of any project. An API without them answers 404: none.
export function useSharedServers(enabled: boolean) {
  return useQuery({
    queryKey: ["shared-servers"],
    queryFn: () => apiFetch<SharedServer[]>("/shared-servers").catch((e: unknown) => {
      if (e instanceof ApiError && e.status === 404) return []
      throw e
    }),
    enabled,
    retry: false,
    staleTime: 60_000,
  })
}

// The compute scope's feature flags. Empty while loading, so an unsupported action never
// flashes into view.
export function useCloudFeatures(pid: string, serviceId?: string): Set<CloudFeature> {
  const scope = useCloudScope(pid)
  const { data } = useUIMenu(pid)
  const id = serviceId ?? scope?.serviceId
  return new Set(id ? (data?.features?.[id] ?? []) : [])
}

// The public networks the operator has made available to this project (GET /project/{pid}/public-networks). None
// means nothing outside the project's networks can reach a server: no SSH from the internet, no load balancer.
export function usePublicNetworks(pid: string, scope: CloudScope | undefined) {
  return useQuery({
    queryKey: ["public-networks", pid, scope?.serviceId],
    queryFn: () => apiFetch<Array<{ id: string; name?: string }>>(`/project/${pid}/public-networks`, { cloud: scope }),
    enabled: !!pid && !!scope,
  })
}

// What the site tells everybody, also without a session: the public docs read it.
export function useSiteConfig() {
  return useQuery({
    queryKey: ["site-config"],
    // A site without a stored configuration answers without data.
    queryFn: async () => (await apiFetch<{ projectMetrics?: boolean } | undefined>("/platform-configuration/default")) ?? {},
    staleTime: 300_000,
  })
}

// Platform feature flags — GET /features (billing, search, ...).
export function useFeatures() {
  return useQuery({
    queryKey: ["features"],
    queryFn: () => apiFetch<string[]>("/features"),
    staleTime: 300_000,
  })
}

// Keyset (cursor) list — the BE-paged read for churny/append-only lists (ledgers,
// bills, cloud resources). Walks server pages via paging.nextMarker and flattens
// them into `rows` for a "Load more" footer. `path` is WITHOUT paging params; the
// hook appends ?limit=&after=. Newest-first (the server default). See AuditPage for
// the rationale that keyset lists don't offer client sort/filter over partial data.
export function useCursorList<T = unknown>(
  key: readonly unknown[],
  path: string,
  // pollWhile: refresh every 5 s while a loaded row matches (a server still being created).
  opts?: { enabled?: boolean; limit?: number; method?: string; cloud?: CloudScope; location?: string; pollWhile?: (row: T) => boolean },
) {
  const limit = opts?.limit ?? 50
  const pollWhile = opts?.pollWhile
  const q = useInfiniteQuery({
    queryKey: [...key, "cursor", limit, ...(opts?.location ? [opts.location] : [])],
    gcTime: opts?.location ? 0 : undefined, // a switch back starts at the first page
    queryFn: ({ pageParam }) => {
      const sep = path.includes("?") ? "&" : "?"
      const url = `${path}${sep}limit=${limit}${pageParam ? `&after=${encodeURIComponent(pageParam as string)}` : ""}`
      return apiFetchEnvelope<T[]>(url, { method: opts?.method, cloud: opts?.cloud })
    },
    initialPageParam: "",
    getNextPageParam: (last) => (last.paging as { nextMarker?: string } | undefined)?.nextMarker ?? undefined,
    enabled: opts?.enabled ?? true,
    refetchInterval: (query) =>
      pollWhile && query.state.data?.pages.some((p) => (p.data ?? []).some(pollWhile)) ? 5000 : false,
  })
  const rows = q.data?.pages.flatMap((p) => p.data ?? []) ?? []
  return { ...q, rows }
}

export function useBillingBills(bp?: string, enabled = !!bp) {
  return useCursorList<Bill>(["bills", bp], `/bill/${bp}`, { enabled })
}

// Why POST /project/{id}/init left a project down (internal/platform/project/status.go Reason*).
export type ProjectInitReason =
  | "disabled_by_operator"
  | "billing_profile_inactive"
  | "billing_profile_suspended"
  | "billing_profile_missing"
  | "scheduled_for_deletion"
  | "deletion_in_progress"
  | "deleted"
  | "not_enabled"

export type ProjectInitResult =
  | { ok: true }
  | { ok: false; status: string; reason: ProjectInitReason; billingProfileStatus?: string; message: string }

// The 409 /init answers for a project it could not bring up: errors.details {status, reason[, billingProfileStatus]}.
export function projectInitRefusal(e: unknown): Extract<ProjectInitResult, { ok: false }> | undefined {
  if (!(e instanceof ApiError) || e.status !== 409) return undefined
  const d = e.details as { status?: unknown; reason?: unknown; billingProfileStatus?: unknown } | undefined
  if (!d || typeof d.reason !== "string" || typeof d.status !== "string") return undefined
  return {
    ok: false,
    status: d.status,
    reason: d.reason as ProjectInitReason,
    billingProfileStatus: typeof d.billingProfileStatus === "string" ? d.billingProfileStatus : undefined,
    message: e.message,
  }
}

// Ensures the project is bootstrapped (project pool) on entry. A new project gets its services
// attached by this very call, and the pages asked for its locations in parallel and got none
// ("No region" until a reload): ask again once it is done. A project the call could not bring up
// (billing profile not active or suspended, an operator's disable, a deletion) resolves to
// { ok: false, reason } so the shell can say why instead of carrying on as if it worked; it is
// asked again when the window regains focus (e.g. after adding billing details in another tab).
export function useProjectInit(pid: string) {
  const qc = useQueryClient()
  return useQuery<ProjectInitResult>({
    queryKey: ["project-init", pid],
    queryFn: async () => {
      try {
        await apiFetchEnvelope(`/project/${pid}/init`, { method: "POST" })
      } catch (e) {
        const refusal = projectInitRefusal(e)
        if (!refusal) throw e
        return refusal
      }
      void qc.invalidateQueries({ queryKey: ["locations", pid] })
      void qc.invalidateQueries({ queryKey: ["ui-menu", pid] })
      void qc.invalidateQueries({ queryKey: ["projects"] })
      // The registry answers 404 until this call has attached the project. Reset, not invalidated: that would wait for a
      // request already on its way, and take the 404 it brings. What was read stays.
      void qc.resetQueries({ queryKey: ["registry", pid], predicate: (q) => q.state.data === undefined })
      return { ok: true }
    },
    enabled: !!pid,
    staleTime: (q) => (q.state.data?.ok === false ? 0 : Infinity),
    refetchOnWindowFocus: (q) => q.state.data?.ok === false,
    retry: 1,
  })
}

// The account's address: whether it is proven, and how the person can sign in or confirm it.
export const accountAddressQuery = {
  queryKey: ["account-details"],
  queryFn: () => apiFetchRaw<{
    email?: string; emailConfirmedAt?: string; canConfirmEmail?: boolean; guestSignInPath?: string
  }>("/account/details"),
}
export const useAddress = () => useQuery(accountAddressQuery).data
