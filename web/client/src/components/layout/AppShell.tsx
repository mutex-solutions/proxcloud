import { useQuery } from "@tanstack/react-query"
import { matchRoutes, NavLink, Outlet, useLocation, useNavigate, useParams } from "react-router-dom"
import {
  AppWindow, Boxes, BarChart3, BookOpen, Camera, Check, ChevronsUpDown, CodeXml, Database, DatabaseZap, Disc3, FileClock, FolderKanban, HardDrive,
  Image, KeyRound, LayoutDashboard, MapPin, LogOut, Monitor, Moon, Network, Package, Scale, Workflow,
  ExternalLink, Search as SearchIcon, Server, ServerCog, Settings, Shield, ShieldCheck, SquareFunction, SquareTerminal, Sun, UserCircle, Users, Wallet, FolderTree, Globe } from "lucide-react"
import { useEffect, useState, type ReactNode } from "react"
import { apiFetch } from "@/lib/api"
import { useAppAccess } from "@/pages/platform/apps/apps"
import { useBareMetalAccess } from "@/lib/baremetal"
import { runnerAccess, useRunnerAccess } from "@/lib/runner-console"
import { useAuth } from "@/lib/auth"
import {
  LocationContext, disabledSandboxProvider, locationName, unanswered, useLocationSwitch, useCloudFeatures, useFeatures, useLocations,
  useCloudRight, useProjects, useProjectInit, useProjectServices, useSharedServers, useUIMenu, type CloudFeature,
} from "@/lib/hooks"
import { EmptyState } from "@/components/empty-state"
import { holds, useAccess, useOrg } from "@/pages/org/useOrg"
import { vaultBindings } from "@/pages/vault/bindings"
import { useTheme, type ThemePref } from "@/lib/theme"
import { Button } from "@/components/ui/button"
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuLabel,
  DropdownMenuSeparator, DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { Kbd } from "@/components/ui/kbd"
import { Skeleton } from "@/components/ui/skeleton"
import {
  Sidebar, SidebarContent, SidebarGroup, SidebarGroupContent, SidebarGroupLabel,
  SidebarHeader, SidebarInset, SidebarMenu, SidebarMenuButton, SidebarMenuItem,
  SidebarProvider, SidebarTrigger,
} from "@/components/ui/sidebar"
import { cn } from "@/lib/utils"
import SearchModal from "@/components/search-modal"
import { ConsoleVersion } from "./ConsoleVersion"
import { ProjectStatusNotice } from "./ProjectStatusNotice"

type Item = {
  to: string
  label: string
  icon: React.ComponentType<{ className?: string }>
  // gating: hidden unless the /init menu carries the service enabled, and/or
  // the /features flag is present. No gate = always visible.
  service?: string
  // Pages that follow the location switch, and the rows that keep them visible.
  resourceType?: string
  feature?: string
  // hidden unless the compute provider serves it (/init features).
  cloudFeature?: CloudFeature
  // hidden unless a service of the project carries the `functions` block (GET /project/{id}/service).
  functions?: boolean
  isoMedia?: boolean
  vault?: boolean
  // hidden unless the menu of /init says so: the API knows the operator's switch and the person's right.
  codingTasks?: boolean
  // hidden unless the project may order physical servers or still rents one (lib/baremetal.ts).
  bareMetal?: boolean
  // hidden unless the site offers an app or the project has one (pages/platform/apps/apps.ts).
  apps?: boolean
  // hidden also while /init loads or when it fails: an entry most sites do not have must not flash.
  waitForMenu?: boolean
  // hidden from the menu unless the person's role in the organization holds it. The page itself shows the API's refusal.
  permission?: string
  // hidden from the menu unless the person may see the credentials of the project.
  credentials?: boolean
}
// forMembers: left out for somebody whose organization role is Basic. It opens nothing there.
type Group = { label: string; items: Item[]; forMembers?: boolean }

function navGroups(pid: string): Group[] {
  const p = `/p/${pid}`
  return [
    {
      label: "Overview",
      items: [{ to: `${p}/dashboard`, resourceType: "TOTAL", label: "Dashboard", icon: LayoutDashboard }],
    },
    {
      label: "Compute",
      items: [
        { to: `${p}/servers`, resourceType: "SERVER", label: "Servers", icon: Server, service: "compute" },
        { to: `${p}/physical-servers`, label: "Physical servers", icon: ServerCog, bareMetal: true },
        { to: `${p}/keypairs`, label: "Key pairs", icon: KeyRound, service: "compute" },
        { to: `${p}/images`, resourceType: "IMAGE", label: "Images", icon: Image, service: "image" },
        { to: `${p}/iso-media`, label: "ISO media", icon: Disc3, isoMedia: true },
      ],
    },
    {
      label: "Storage",
      items: [
        { to: `${p}/volumes`, resourceType: "VOLUME", label: "Volumes", icon: HardDrive, service: "volumev3" },
        { to: `${p}/snapshots`, label: "Snapshots", icon: Camera, service: "volumev3", cloudFeature: "volumeSnapshots" },
        { to: `${p}/object-storage`, resourceType: "BUCKET", label: "Object storage", icon: Database, service: "object-store" },
        { to: `${p}/s3-keys`, label: "S3 access keys", icon: KeyRound, service: "object-store", credentials: true },
        { to: `${p}/file-shares`, resourceType: "SHARE", label: "File shares", icon: FolderTree, service: "shares" },
        { to: `${p}/dns`, label: "DNS", icon: Globe, service: "dns" },
      ],
    },
    {
      label: "Network",
      items: [
        { to: `${p}/networks`, resourceType: "NETWORK", label: "Networks", icon: Network, service: "network" },
        { to: `${p}/load-balancers`, resourceType: "LOAD_BALANCER", label: "Load balancers", icon: Scale, service: "network" },
        { to: `${p}/certificates`, label: "Certificates", icon: ShieldCheck, service: "network" },
        { to: `${p}/security-groups`, resourceType: "SECURITY_GROUP", label: "Security groups", icon: Shield, service: "network" },
      ],
    },
    {
      label: "Platform",
      items: [
        { to: `${p}/kubernetes`, resourceType: "KUBERNETES_CLUSTER", label: "Kubernetes", icon: Boxes, service: "kubernetes" },
        // DatabaseZap: plain Database is taken by object storage above.
        { to: `${p}/databases`, resourceType: "DATABASE_CLUSTER", label: "Databases", icon: DatabaseZap, service: "database" },
        { to: `${p}/sandboxes`, resourceType: "SANDBOX", label: "Sandboxes", icon: SquareTerminal, service: "sandbox" },
        { to: `${p}/coding`, label: "Coding tasks", icon: CodeXml, codingTasks: true },
        { to: `${p}/functions`, resourceType: "FUNCTION", label: "Functions", icon: SquareFunction, service: "sandbox", functions: true },
        { to: `${p}/runners`, label: "GitHub runners", icon: Workflow, service: "compute", cloudFeature: "runnerPreview", waitForMenu: true },
        { to: `${p}/registry`, resourceType: "REGISTRY", label: "Container registry", icon: Package, service: "registry", waitForMenu: true },
        { to: `${p}/apps`, label: "Apps", icon: AppWindow, apps: true },
        { to: `${p}/vault`, label: "Managed Vault", icon: KeyRound, vault: true },
      ],
    },
    {
      label: "Billing",
      forMembers: true,
      items: [
        // One entry: Funds, Cards, History, Savings plans and Credits are tabs of the Billing page.
        { to: `${p}/billing`, label: "Billing", icon: Wallet, feature: "billing" },
      ],
    },
    {
      label: "Organization",
      forMembers: true,
      items: [
        { to: `${p}/org/billing`, label: "Billing", icon: BarChart3 },
        { to: `${p}/org/members`, label: "Members", icon: Users },
        { to: `${p}/org/projects`, label: "Projects", icon: Boxes },
        { to: `${p}/org/audit`, label: "Audit log", icon: FileClock, permission: "organization:audit" },
        { to: `${p}/org/roles`, label: "Roles", icon: Shield },
        { to: `${p}/org/sso`, label: "Single sign-on", icon: KeyRound },
        { to: `${p}/org/settings`, label: "Settings", icon: Settings },
      ],
    },
  ]
}

// The menu and routes share one check. A provider can stop offering a type without hiding existing rows;
// an explicit site-wide hide still wins, including before a detail link looks up its row.
function useNavGate(pid: string) {
  const init = useUIMenu(pid)
  const locations = useLocations(pid)
  const { data: features } = useFeatures()
  const cloudFeatures = useCloudFeatures(pid)
  const runner = useRunnerAccess(pid, init.isSuccess && cloudFeatures.has("runnerPreview") && init.data?.menu?.items?.compute?.enabled === true && !init.data.menu.hiddenServices?.includes("compute"))
  const bareMetal = useBareMetalAccess(pid)
  const apps = useAppAccess(pid)
  const services = useProjectServices(pid)
  const functionsOn = services.data?.filter((s) => s.functions) ?? []
  const items = init.data?.menu?.items
  const places = locations.data?.filter((entry) => entry.location) ?? []
  // With no enabled provider there is no entry to carry the project's retained row counts.
  const noProviders = locations.data?.length === 0
  const counts = useQuery({
    queryKey: ["locations", pid, "counts"],
    queryFn: () => apiFetch<Record<string, number>>(`/project/${pid}/resources/counts?includeDefaultGroups=true`),
    enabled: noProviders,
  })
  const featureSet = features ? new Set(features) : undefined
  const allows = (it: Item, at?: string) => {
    if (it.codingTasks) return init.data?.menu?.codingTasks === true
    if (it.vault) return init.isSuccess && !init.data?.menu?.hiddenServices?.includes("vault") && services.isSuccess && vaultBindings(services.data).length > 0
    if (it.bareMetal) return bareMetal.allowed
    if (it.apps) return apps.allowed
    if (it.isoMedia) return !init.data?.menu?.hiddenServices?.includes("server-media") && (services.data?.some((s) => s.provider === "proxmox") ?? false)
    if (it.waitForMenu && !items) return false
    const type = it.resourceType
    // Before resolving a deep link, rows anywhere in the project suffice. Then check only the selected location.
    const rows = type && (noProviders ? counts.data?.[type] : locations.data?.some((entry) =>
      (!at || entry.location === at) && entry.counts?.[type]
    ))
    const retained = rows || (type === "REGISTRY" && init.data?.menu?.retainedRegistryTokens) ||
      (type === "SANDBOX" && disabledSandboxProvider(services.data, at))
    if (it.service && init.data?.menu?.hiddenServices?.includes(it.service)) return false
    if (it.service && items) {
      const service = items[it.service]
      // An operator's custom link with the same name is not an enabled service.
      if (service ? service.enabled !== true || service.newMenuItem === true : !retained) return false
    }
    // As in useLocations, a managed provider without a location is available everywhere.
    const providers = type === "KUBERNETES_CLUSTER" || type === "DATABASE_CLUSTER" ? locations.data : places
    // Keep the site menu on single-location projects. A function needs a sandbox service that runs functions here.
    if (type && !retained && ["BUCKET", "SHARE", "SANDBOX", "FUNCTION", "REGISTRY"].includes(type)) {
      if (at && !locations.data?.some((entry) => (!entry.location || entry.location === at) &&
        entry.resourceTypes?.includes(it.functions ? "SANDBOX" : type) &&
        (!it.functions || functionsOn.some((s) => s.id === entry.serviceId)))) return false
    } else if ((places.length || noProviders) && type && type !== "TOTAL" && !retained && !providers?.some((entry) =>
      (!at || !entry.location || entry.location === at) && entry.resourceTypes?.includes(type === "LOAD_BALANCER" ? "NETWORK" : type)
    )) return false
    if (it.feature && featureSet && !featureSet.has(it.feature)) return false
    if (it.cloudFeature && !cloudFeatures.has(it.cloudFeature)) return false
    if (it.cloudFeature === "runnerPreview" && (!runner.isSuccess || !runnerAccess(runner.data))) return false
    // Unlike the gates above, hidden also while the services load: an entry nobody offers must not flash.
    if (it.functions && !functionsOn.length && !retained) return false
    return true
  }
  // Until /init and the locations have answered, the provider's features are unknown: a route waits, the menu does not.
  return { items, allows, pending: unanswered(init) || unanswered(locations) || counts.isLoading, servicesPending: unanswered(services), runnerPending: runner.isLoading, bareMetalPending: bareMetal.pending, apps }
}

function gatedNavGroups(pid: string, { items, allows }: ReturnType<typeof useNavGate>, at?: string): Group[] {
  // Admin Custom Menu items (newMenuItem:true) render as a trailing "More" group.
  const more: Group[] = []
  if (items) {
    const customs = Object.entries(items)
      .filter(([, v]) => (v as Record<string, unknown>)?.newMenuItem === true && (v as Record<string, unknown>)?.enabled === true)
      .sort((a, b) => Number((a[1] as Record<string, unknown>).order ?? 0) - Number((b[1] as Record<string, unknown>).order ?? 0))
    if (customs.length) {
      more.push({
        label: "More",
        items: customs.map(([slug, v]) => ({
          to: `/p/${pid}/more/${slug}`,
          label: ((v as Record<string, unknown>).displayName as string) ?? slug,
          icon: ExternalLink,
        })),
      })
    }
  }
  return navGroups(pid)
    .map((g) => ({ ...g, items: g.items.filter((it) => allows(it, at)) }))
    .filter((g) => g.items.length > 0)
    .concat(more)
}

// Match the same paths as the router, including a resource below the page and case variants.
const pages = navGroups(":pid").flatMap((g) => g.items).map((item) => ({ path: `${item.to}/*`, item }))

const THEME_OPTIONS: Array<{ value: ThemePref; label: string; icon: React.ComponentType<{ className?: string }> }> = [
  { value: "light", label: "Light", icon: Sun },
  { value: "dark", label: "Dark", icon: Moon },
  { value: "system", label: "System", icon: Monitor },
]

function ThemeMenu() {
  const { pref, dark, setPref } = useTheme()
  const Icon = dark ? Moon : Sun
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="ghost" size="icon" aria-label="Theme">
          <Icon className="size-4" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        {THEME_OPTIONS.map((opt) => (
          <DropdownMenuItem
            key={opt.value}
            onClick={(e) => setPref(opt.value, { x: e.clientX, y: e.clientY })}
          >
            <opt.icon className="mr-2 size-4" /> {opt.label}
            {pref === opt.value && <Check className="ml-auto size-4" />}
          </DropdownMenuItem>
        ))}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

// A component of its own: the answer about the organization then renders this entry again, not the page with its open menus.
function Permitted({ pid, permission, children }: { pid: string; permission: string; children: ReactNode }) {
  const { org } = useOrg(pid)
  return holds(org?.currentUserPermissions, permission) ? children : null
}

function WithCredentials({ pid, children }: { pid: string; children: ReactNode }) {
  return useCloudRight(pid, "api_access") ? children : null
}

// The role's exact name: an organization may have a role of its own called BASIC.
function NotForBasic({ pid, children }: { pid: string; children: ReactNode }) {
  return useOrg(pid).org?.currentUserRole === "Basic" ? null : children
}

// A component of its own, as Permitted. Somebody in the project without the right to read it has no menu (/init), and may
// still have a server: the organization then says whether access is given here.
function SharedServerItems({ pid }: { pid: string }) {
  const navigate = useNavigate()
  const { org } = useOrg(pid)
  const servers = useSharedServers(!!useAccess(pid, org)).data
  if (!servers?.length) return null
  return (
    <>
      <DropdownMenuSeparator />
      <DropdownMenuLabel className="text-eyebrow py-1">Servers shared with you</DropdownMenuLabel>
      {servers.map((s) => (
        <DropdownMenuItem key={s.id} onClick={() => navigate(`/shared-servers/${s.id}`)}>
          <span className="truncate">{s.name}</span>
        </DropdownMenuItem>
      ))}
    </>
  )
}

export function AppShell() {
  const params = useParams()
  const { pid = "" } = params
  const auth = useAuth()
  const navigate = useNavigate()
  const location = useLocation()
  const { data: projects } = useProjects()
  const current = projects?.find((p) => p.id === pid)
  const gate = useNavGate(pid)
  const match = matchRoutes(pages, location.pathname)?.[0]
  const item = match?.route.item
  const detail = match?.params["*"]?.split("/")[0]
  const rowId = detail?.toLowerCase() === "new" ? undefined : detail
  // Wait for the project-wide gate before looking up a deep link. The row can then move us to its own location.
  const waiting = item && (item.bareMetal ? gate.bareMetalPending : item.apps ? gate.apps.pending : (item.service || item.feature || item.cloudFeature || item.isoMedia || item.vault || item.codingTasks) && (gate.pending || (item.cloudFeature === "runnerPreview" && gate.runnerPending) || ((item.functions || item.isoMedia || item.vault || item.resourceType === "SANDBOX") && gate.servicesPending)))
  const base = !waiting && item?.resourceType && gate.allows(item) ? match?.pathnameBase : undefined
  const { pending, selection, searchPlaces } = useLocationSwitch(pid, base, rowId, item?.resourceType)
  const at = selection?.current.location
  const gatedGroups = gatedNavGroups(pid, gate, at)
  const hidden = item && !gate.allows(item, at) ? item : undefined
  const [searchOpen, setSearchOpen] = useState(false)
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault()
        setSearchOpen((o) => !o)
      }
    }
    window.addEventListener("keydown", onKey)
    return () => window.removeEventListener("keydown", onKey)
  }, [])
  // A project /init could not bring up (billing not active, suspended, operator's disable, deletion) gets a notice saying
  // why, instead of the pages carrying on as if it worked (#216).
  const { data: init } = useProjectInit(pid)
  const menu = useUIMenu(pid)

  const email = auth.user?.profile.email
  const initial = (email ?? "?").slice(0, 1).toUpperCase()

  return (
    <SidebarProvider style={{ "--sidebar-width": "16rem" } as React.CSSProperties}>
      <Sidebar collapsible="icon">
        <SidebarHeader className="gap-0 p-0">
          {/* Wordmark + console chip; collapses to the dot mark on the icon rail. */}
          <div className="flex h-[var(--navbar-height)] shrink-0 items-center gap-2.5 border-b border-sidebar-border px-4 group-data-[collapsible=icon]:justify-center group-data-[collapsible=icon]:px-0">
            <NavLink to={pid ? `/p/${pid}/dashboard` : "/"} className="flex items-center gap-2">
              <span className="font-display text-[1.0625rem] font-semibold tracking-tight text-sidebar-foreground group-data-[collapsible=icon]:hidden">
                ProxCloud<span className="text-primary">.</span>
              </span>
              <span className="hidden size-6 items-center justify-center bg-primary font-display text-sm font-bold text-primary-foreground group-data-[collapsible=icon]:flex">
                S
              </span>
            </NavLink>
            <span className="border border-sidebar-border px-1.5 py-px font-mono text-[0.625rem] leading-4 font-medium tracking-[0.08em] text-sidebar-foreground uppercase group-data-[collapsible=icon]:hidden">
              console
            </span>
          </div>

          {/* Project switcher */}
          <SidebarMenu className="px-2 pt-3 pb-1">
            <SidebarMenuItem>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <SidebarMenuButton tooltip={current?.name ?? "Select project"} className="h-9 border border-sidebar-border bg-card font-medium group-data-[collapsible=icon]:border-0 group-data-[collapsible=icon]:bg-transparent">
                    <Boxes className="size-4" />
                    <span className="truncate">{current?.name ?? "Select project"}</span>
                    <ChevronsUpDown className="ml-auto size-3.5 text-muted-foreground" />
                  </SidebarMenuButton>
                </DropdownMenuTrigger>
                <DropdownMenuContent className="w-56" align="start">
                  <DropdownMenuLabel className="text-eyebrow py-1">Projects</DropdownMenuLabel>
                  {(projects ?? []).map((p) => (
                    <DropdownMenuItem key={p.id} onClick={() => navigate(`/p/${p.id}/dashboard`)}>
                      <span className="truncate">{p.name}</span>
                      {p.id === pid && <Check className="ml-auto size-4" />}
                    </DropdownMenuItem>
                  ))}
                  <SharedServerItems pid={pid} />
                  <DropdownMenuSeparator />
                  <DropdownMenuItem onClick={() => navigate(`/p/${pid}/org/projects`)}>
                    <FolderKanban className="mr-2 size-4" /> All projects
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </SidebarMenuItem>
            {selection && (
              <SidebarMenuItem>
                <DropdownMenu>
                  <DropdownMenuTrigger asChild>
                    <SidebarMenuButton
                      aria-label={`Location: ${locationName(selection.current)}`}
                      tooltip={`Location: ${locationName(selection.current)}`}
                      className="h-9 border border-sidebar-border bg-card font-medium group-data-[collapsible=icon]:border-0 group-data-[collapsible=icon]:bg-transparent"
                    >
                      <MapPin className="size-4" />
                      <span className="truncate">{locationName(selection.current)}</span>
                      <ChevronsUpDown className="ml-auto size-3.5 text-muted-foreground" />
                    </SidebarMenuButton>
                  </DropdownMenuTrigger>
                  <DropdownMenuContent className="w-56" align="start">
                    <DropdownMenuLabel className="text-eyebrow py-1">Location</DropdownMenuLabel>
                    {selection.choices.map((place) => (
                      <DropdownMenuItem key={place.location} onClick={() => selection.select(place.location)} aria-current={place.location === at}>
                        <span className="truncate">{locationName(place)}</span>
                        <span className="text-muted-foreground">{place.country}</span>
                        {place.location === at && <Check className="ml-auto size-4" />}
                      </DropdownMenuItem>
                    ))}
                  </DropdownMenuContent>
                </DropdownMenu>
              </SidebarMenuItem>
            )}
          </SidebarMenu>
        </SidebarHeader>

        <SidebarContent>
          {gatedGroups.map((g) => {
            const group = (
            <SidebarGroup key={g.label}>
              <SidebarGroupLabel>{g.label}</SidebarGroupLabel>
              <SidebarGroupContent>
                <SidebarMenu>
                  {g.items.map((it) => {
                    const entry = (
                      <SidebarMenuItem key={it.to}>
                        <SidebarMenuButton
                          asChild
                          tooltip={it.label}
                          isActive={location.pathname.startsWith(it.to)}
                        >
                          <NavLink to={selection && it.resourceType ? it.to + selection.search : it.to}>
                            <it.icon className="size-4" />
                            <span>{it.label}</span>
                          </NavLink>
                        </SidebarMenuButton>
                      </SidebarMenuItem>
                    )
                    if (it.credentials) return <WithCredentials key={it.to} pid={pid}>{entry}</WithCredentials>
                    return it.permission ? <Permitted key={it.to} pid={pid} permission={it.permission}>{entry}</Permitted> : entry
                  })}
                </SidebarMenu>
              </SidebarGroupContent>
            </SidebarGroup>
            )
            return g.forMembers ? <NotForBasic key={g.label} pid={pid}>{group}</NotForBasic> : group
          })}
        </SidebarContent>
        <ConsoleVersion version={menu.data?.version} />
      </Sidebar>

      <SidebarInset>
        <header className="sticky top-0 z-20 flex h-[var(--navbar-height)] shrink-0 items-center gap-2 border-b border-border-strong bg-background px-4 md:px-6">
          <SidebarTrigger />

          {/* Search: full trigger ≥md, icon-only below. */}
          <button
            type="button"
            className="hidden h-8 w-60 cursor-pointer items-center gap-2 border border-input bg-card pr-1.5 pl-2.5 font-mono text-[0.8125rem] text-muted-foreground outline-none transition-colors hover:border-border-strong hover:text-foreground focus-visible:border-ring focus-visible:ring-[3px] focus-visible:ring-ring md:flex"
            onClick={() => setSearchOpen(true)}
          >
            <SearchIcon className="size-4 shrink-0" aria-hidden="true" />
            <span className="truncate">Search…</span>
            <Kbd className="ml-auto">⌘K</Kbd>
          </button>
          <Button
            variant="ghost"
            size="icon"
            className="md:hidden"
            aria-label="Search"
            onClick={() => setSearchOpen(true)}
          >
            <SearchIcon className="size-4" />
          </Button>

          <div className="ml-auto flex items-center gap-1.5">
            <Button variant="ghost" size="sm" asChild>
              <NavLink to="/docs">
                <BookOpen className="size-4" />
                <span className="max-md:sr-only">Docs</span>
              </NavLink>
            </Button>
            <ThemeMenu />
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button variant="outline" size="sm" className="gap-2 px-1.5 font-sans text-sm font-normal tracking-normal normal-case has-[>svg]:px-1.5">
                  <span className={cn("flex size-5 items-center justify-center bg-foreground font-mono text-[11px] font-semibold text-background")}>
                    {initial}
                  </span>
                  <span className="hidden max-w-44 truncate pr-1 lg:inline">{email ?? "Account"}</span>
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end" className="w-60">
                {/* Identity first (the email people recognize); the opaque OIDC
                    subject stays visible but demoted to fine print. */}
                <DropdownMenuLabel className="flex flex-col gap-0.5">
                  <span className="truncate font-medium">{email ?? "Account"}</span>
                  <span className="truncate font-mono text-[11px] font-normal text-muted-foreground">
                    {auth.user?.profile.sub}
                  </span>
                </DropdownMenuLabel>
                <DropdownMenuSeparator />
                <DropdownMenuItem onClick={() => navigate(`/p/${pid}/account`)}>
                  <UserCircle className="mr-2 size-4" /> Account settings
                </DropdownMenuItem>
                <DropdownMenuItem onClick={() => void auth.signoutRedirect()}>
                  <LogOut className="mr-2 size-4" /> Sign out
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
        </header>
        <SearchModal pid={pid} places={searchPlaces} open={searchOpen} onOpenChange={setSearchOpen} />
        <main className="flex-1 px-4 py-6 md:px-6">
          <div className="mx-auto w-full max-w-6xl">
            <ProjectStatusNotice pid={pid} init={init} />
            {pending || waiting ? <Skeleton className="h-64" /> : hidden?.apps && gate.apps.failed ? (
              <EmptyState
                title="Apps could not be loaded"
                hint="Try again in a moment."
                action={<Button variant="outline" onClick={gate.apps.retry}>Retry</Button>}
              />
            ) : hidden && menu.isLoadingError ? (
              // Not read is not the same as not offered: do not say that the operator left it out.
              <EmptyState
                title="This project's menu could not be loaded"
                hint={`It says whether this project has ${hidden.label}. Try again in a moment.`}
                action={<Button variant="outline" onClick={() => void menu.refetch()}>Retry</Button>}
              />
            ) : hidden ? (
              <EmptyState
                title={`${hidden.label} is not available in this project`}
                hint="Your operator has not enabled it for this project's location."
              />
            ) : (
              <LocationContext.Provider value={selection}>
                {/* A draft belongs to one project and route target, even when both rows are cached in this location. */}
                <Outlet key={JSON.stringify([at, params])} />
              </LocationContext.Provider>
            )}
          </div>
        </main>
      </SidebarInset>
    </SidebarProvider>
  )
}
