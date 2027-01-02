// Install an app on one page: what the app asks for, and next to it what will be made, its price and every DNS record.
import { useEffect, useRef, useState } from "react"
import { Link, useNavigate, useParams } from "react-router-dom"
import { keepPreviousData, useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { EmptyState } from "@/components/empty-state"
import { LoadError } from "@/components/load-error"
import { PageHeader } from "@/components/layout/PageHeader"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Skeleton } from "@/components/ui/skeleton"
import { ApiError, apiFetch } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { createOnce } from "@/lib/create-key"
import { fmtMiB, fmtMoney } from "@/lib/format"
import { sameService, useCloudList, useLocations, useProjectId, usePublicNetworks } from "@/lib/hooks"
import { gpuFromFlavor } from "@/lib/quota"
import type { CloudResource } from "@/lib/types"
import { TodoItems } from "@/pages/network/TodoItems"
import type { TodoItem } from "@/pages/network/certificates"
import { isPrivateNetwork, networkName } from "@/pages/network/networkFields"
import {
  type BillingResource, type Flavor, flavorBillingResource, monthlyPrice, priceError, pricesPending, useBulkAction, usePricePreview,
  volumeBillingResource,
} from "@/pages/servers/serverFields"
import { AppFields, Field, ProblemSummary } from "./AppFields"
import { AppCrumbs, WhyNot } from "./AppParts"
import { RedirectAddress, VpnWays } from "./VpnFields"
import { API_ACCESS, FIELD, MANAGE, appsKey, externalSignIn, formValues, headscaleFields, isVpnNetwork, problemsOf, shownFields, useAppOffers, useAppRight, type AppOffer, type AppProblem, type AppSize, type VpnCheck, vpnOffers } from "./apps"

export default function AppInstallPage() {
  const pid = useProjectId()
  const { app } = useParams()
  const offers = useAppOffers(pid)
  const [picked, pick] = useState<string>()
  const places = useLocations(pid).data
  const ways = vpnOffers(offers.data?.apps ?? [])
  const vpn = app === "vpn" && ways.length > 0
  // The API asks for both before it looks at the form of an app with a certificate.
  const rights: Record<string, boolean | undefined> = { [MANAGE]: useAppRight(pid, "manage"), [API_ACCESS]: useAppRight(pid, "api_access") }
  const usable = ways.filter((o) => o.locations.some((l) => l.ready) && (o.name !== "vpn-headscale" || rights[API_ACCESS] !== false))
  const offer = vpn ? usable.find((o) => o.name === picked) ?? usable[0]
    : offers.data?.apps.find((o) => o.name === app && !ways.includes(o))
  const needed = offer?.roles.some((r) => r.certificate) ? [MANAGE, API_ACCESS] : [MANAGE]
  const missing = needed.find((key) => rights[key] === false)
  const title = vpn ? "Install VPN" : offer ? `Install ${offer.title}` : "Install an app"
  return (
    <>
      <PageHeader title={title} breadcrumb={<AppCrumbs page={title} />} description={vpn ? undefined : offer?.summary} />
      {offers.isLoading || ((vpn || offer) && !missing && needed.some((key) => !rights[key])) ? <Skeleton className="h-64" />
        : offers.error ? <p role="alert" className="text-sm text-destructive-text">{offers.error.message}</p>
        : missing && (vpn || offer) ? <EmptyState title="You cannot install this app in this project" hint={`It needs the permission ${missing}.`} />
        : !vpn && !offer ? <EmptyState title="This app is not offered" hint="Your operator has not switched it on." action={<Button asChild variant="outline"><Link to={`/p/${pid}/apps`}>All apps</Link></Button>} />
        : <>
          {vpn && <VpnWays offers={ways} places={places} selected={offer?.name} canUseHeadscale={rights[API_ACCESS]} onSelect={pick} />}
          {offer && (offer.locations.some((l) => l.ready)
            ? <InstallForm key={`${pid} ${offer.name}`} pid={pid} offer={offer} cloudEnding={offers.data?.cloudEnding ?? ""} vpn={vpn} />
            : <WhyNotAnywhere pid={pid} offer={offer} />)}
        </>}
    </>
  )
}

const WhyNotAnywhere = ({ pid, offer }: { pid: string; offer: AppOffer }) => <WhyNot offer={offer} places={useLocations(pid).data} />

const ONE_OF_EACH = { name: "Name", serviceId: "Location", networkId: "Network", publicNetworkId: "Public network", keyName: "SSH key" }

function InstallForm({ pid, offer, cloudEnding, vpn }: { pid: string; offer: AppOffer; cloudEnding: string; vpn: boolean }) {
  const navigate = useNavigate()
  const qc = useQueryClient()
  const places = useLocations(pid).data
  const [name, setName] = useState(offer.name)
  const [serviceId, setServiceId] = useState(() => offer.locations.find((l) => l.ready)?.serviceId ?? "")
  const [pickedNetwork, setNetwork] = useState("")
  const [pickedPublic, setPublic] = useState("")
  const [keyName, setKeyName] = useState("")
  const [sizes, setSizes] = useState<Record<string, { flavorId?: string; diskGiB?: string }>>({})
  const tailscale = vpn && offer.name === "vpn-tailscale"
  const headscale = vpn && offer.name === "vpn-headscale"
  const email = useAuth().user?.profile.email
  const [typed, setTyped] = useState<Record<string, unknown>>(headscale && email ? { adminEmail: email } : {})
  const [wantsCloudName, setCloudName] = useState(false)
  const [agreed, setAgreed] = useState<Record<string, string>>({}) // to replace exactly these values, by the record's id

  const region = places?.find((p) => p.serviceId === serviceId)?.region
  const scope = region ? { serviceId, region } : undefined
  const allNetworks = useCloudList(pid, "NETWORK")
  const networks = (allNetworks.data ?? []).filter((n) => sameService(n, { serviceId }) && (vpn ? isVpnNetwork(n) && !(headscale && n.data?.network?.dhcp === true) : n.externalId && isPrivateNetwork(n)))
  const needsPublic = offer.roles.some((r) => r.public)
  const allPublic = usePublicNetworks(pid, vpn && !needsPublic ? undefined : scope)
  const publicNetworks = allPublic.data ?? []
  const keys = (useCloudList(pid, "KEYPAIR").data ?? []).filter((k) => sameService(k, { serviceId })).map((k) => String(k.data?.keypair?.name ?? k.name))
  const networkId = networks.length === 1 ? networks[0].externalId! : vpn && !networks.some((n) => n.externalId === pickedNetwork) ? "" : pickedNetwork
  const publicNetworkId = publicNetworks.length === 1 ? publicNetworks[0].id : pickedPublic

  const shown = shownFields(offer.form ?? [], typed)
  // A provider is registered with the host name, and the name of this cloud is only known after the install.
  const external = headscale && externalSignIn(shown.find((f) => f.key === "signIn")?.value)
  const named = !!cloudEnding && !!offer.cloudNameField && !external
  const cloudName = wantsCloudName && named
  const own = shown.filter((f) => !(cloudName && f.key === offer.cloudNameField))
  const fields = headscale ? headscaleFields(own) : own
  const hostname = fields.find((f) => f.key === offer.cloudNameField)?.value
  const data = {
    app: offer.name, version: offer.version, name: name.trim(), networkId,
    ...(needsPublic ? { publicNetworkId } : {}),
    ...(keyName ? { keyName } : {}),
    roles: Object.fromEntries(Object.entries(sizes).map(([role, s]) => [role, {
      ...(s.flavorId ? { flavorId: s.flavorId } : {}), ...(s.diskGiB ? { diskGiB: Number(s.diskGiB) } : {}),
    }])),
    values: formValues(fields, typed),
    ...(cloudName ? { cloudName: true } : {}),
  }

  // The API checks the form when it opens, and each time a field is left or something is chosen. Every check has a key of its
  // own, so an answer that comes late is not shown in place of a newer one. The form itself is not in the key: it can hold a
  // password.
  const request = JSON.stringify([serviceId, data])
  const order = JSON.stringify([serviceId, offer.version, data.roles])
  const attachment = JSON.stringify([serviceId, networkId])
  const [turn, setTurn] = useState(0)
  const [asked, setAsked] = useState("") // the form that the newest check was about
  const recheck = () => setTurn((n) => n + 1)
  const check = useQuery({
    queryKey: [...appsKey(pid), "check", offer.name, offer.version, turn],
    queryFn: async () => {
      setAsked(request)
      try {
        const answer = await apiFetch<{ problems: AppProblem[]; items: TodoItem[]; roles: AppSize[]; vpn?: VpnCheck }>(`/project/${pid}/apps/check`, { method: "POST", cloud: scope, body: { serviceId, data } })
        return { ...answer, order, attachment, hostname, sent: data }
      } catch (e) {
        // The app can have a new version since the page was opened: the form then follows it.
        if (e instanceof ApiError && e.status === 409) void qc.invalidateQueries({ queryKey: [...appsKey(pid), "offers"] })
        throw e
      }
    },
    enabled: !!scope && !allNetworks.isPending && !(needsPublic && allPublic.isPending), // a network that is the only one is chosen by then
    placeholderData: keepPreviousData,
    retry: false,
    gcTime: 0,
    staleTime: Infinity,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
  })
  const [left, setLeft] = useState<string[]>([])
  const [pressed, setPressed] = useState(false) // Install, at least once
  const [refused, setRefused] = useState<{ turn: number; problems: AppProblem[] }>()
  const problems = refused?.turn === turn ? refused.problems : check.data?.problems ?? []
  // The records, the price and the problems on the page are those of the form as it is now.
  const current = check.isSuccess && !check.isFetching && !check.isPlaceholderData && asked === request
  const reviewed = current && !check.data.problems.length
  // Do not flag untouched inputs before Install, except for populated Advanced fields the customer would not see.
  const typedFields = new Set(["name", ...fields.filter((f) => !(current && f.advanced && f.value !== "")).map((f) => f.key), ...(turn ? [] : ["networkId", "publicNetworkId"])])
  // What the last check said of a value is no answer to the one that was typed since. Shown when the field is left, it would
  // also move the button that is being pressed.
  const valueIn = (form: typeof data | undefined, field: string) => JSON.stringify(field === "name" ? form?.name : form?.values[field])
  const visible = problems.filter((p) => pressed || !typedFields.has(p.field) ||
    (left.includes(p.field) && valueIn(check.data?.sent, p.field) === valueIn(data, p.field)))
  const problem = (field: string) => visible.find((p) => p.field === field)?.message
  const labels: Record<string, string> = {
    ...ONE_OF_EACH, ...Object.fromEntries(fields.map((f) => [f.key, f.label])),
    ...Object.fromEntries(offer.roles.flatMap((r) => [[`roles.${r.name}.flavorId`, `Size of ${r.name}`], [`roles.${r.name}.diskGiB`, `Disk of ${r.name}`]])),
  }
  const summarized = pressed ? problems : visible.filter((p) => !Object.hasOwn(labels, p.field))
  const needsRecords = offer.roles.some((r) => r.public || r.certificate)
  const sizingProblem = offer.roles.some((r) => problem(`roles.${r.name}.flavorId`) || problem(`roles.${r.name}.diskGiB`)) || !!problem("keyName")

  const vpnCheck = networkId && check.data?.attachment === attachment ? check.data.vpn : undefined
  const redirectUri = check.data?.hostname === hostname ? check.data?.vpn?.redirectUri : undefined
  const items = check.data?.items ?? []
  const agreement = Object.fromEntries(items.filter((i) => i.replace?.length && agreed[i.id] === JSON.stringify(i.replace)).map((i) => [i.id, i.replace]))

  const install = useMutation({
    mutationFn: () => createOnce<CloudResource>(`/project/${pid}/cloud`, {
      method: "POST", cloud: scope, body: { type: "APP", data: { ...data, ...(Object.keys(agreement).length ? { replace: agreement } : {}) } },
    }),
    gcTime: 0,
    onSuccess: () => {
      toast.success(`${offer.title} is being installed`)
      void qc.invalidateQueries({ queryKey: ["cloud", pid, "APP"] })
    },
    onError: (e) => {
      const found = problemsOf(e)
      setRefused(found.length ? { turn, problems: found } : undefined)
    },
  })
  // Nothing is made before the customer could see every record of this very form and agree to replace what stands there.
  const answerDue = useRef(false)
  const submit = () => {
    setPressed(true)
    // Given to this call, so it does not run once the customer has gone to another page.
    if (reviewed) return install.mutate(undefined, { onSuccess: (row) => navigate(`/p/${pid}/apps/${row.id}`) })
    install.reset()
    answerDue.current = true
    if (!check.isFetching || asked !== request) recheck()
  }
  const summary = useRef<HTMLDivElement>(null)
  useEffect(() => { if (install.error) summary.current?.scrollIntoView({ block: "center" }) }, [install.error])
  useEffect(() => { // the answer to Install, not to a field that was left
    if (!answerDue.current || check.isFetching) return
    answerDue.current = false
    if (check.data?.problems.length) summary.current?.scrollIntoView({ block: "center" })
  }, [check.isFetching, check.data])

  return (
    <form
      className="grid items-start gap-6 lg:grid-cols-[minmax(0,1fr)_22rem]"
      autoComplete="off"
      noValidate
      onSubmit={(e) => { e.preventDefault(); submit() }}
      onBlur={(e) => {
        const id = e.target.id
        const field = id.startsWith(FIELD) ? id.slice(FIELD.length) : id === "app-name" ? "name" : ""
        if (field && !left.includes(field)) setLeft([...left, field])
        if (e.target instanceof HTMLInputElement && asked !== request) recheck()
      }}
    >
      <div className="grid min-w-0 gap-5">
        <div ref={summary} className="empty:hidden">
          {summarized.length > 0 ? <ProblemSummary title="This app cannot be installed yet" problems={summarized} labels={labels} />
            : install.error && !problemsOf(install.error).length && <p role="alert" className="border border-destructive/40 bg-destructive/10 p-3 text-sm">{install.error.message}</p>}
        </div>
        <Field id="app-name" label="Name" help="What the app is called in this project." problem={problem("name")}>
          {(props) => <Input {...props} value={name} autoComplete="off" onChange={(e) => setName(e.target.value)} />}
        </Field>
        {(vpn || offer.locations.length > 1) && (
          <Field id="app-serviceId" label="Location" problem={problem("serviceId")}>
            {(props) => (
              <Select value={serviceId} onValueChange={(v) => { setServiceId(v); setNetwork(""); setPublic(""); setKeyName(""); if (vpn) setTyped((t) => ({ ...t, networks: [] })); recheck() }}>
                <SelectTrigger {...props} className="w-full"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {offer.locations.map((l) => <SelectItem key={l.serviceId} value={l.serviceId} disabled={!l.ready}>{places?.find((p) => p.serviceId === l.serviceId)?.displayName ?? l.serviceId}</SelectItem>)}
                </SelectContent>
              </Select>
            )}
          </Field>
        )}
        {!vpn && <WhyNot offer={offer} places={places} />}
        {allNetworks.error && !allNetworks.data ? <LoadError subject="networks" error={allNetworks.error} retry={allNetworks.refetch} /> : (vpn || networks.length !== 1 || problem("networkId")) && (
          <Field id="app-networkId" label={vpn ? "Attached private network" : "Network"} problem={problem("networkId")}
            help={networks.length ? headscale && "The platform must assign the addresses of this network. Networks with DHCP are not listed."
              : <>{headscale ? "Headscale needs a network of this project where the platform assigns the addresses, without DHCP." : "The app's servers need a network of this project."} <Link className="underline underline-offset-4" to={`/p/${pid}/networks`}>Create one</Link> first.</>}>
            {(props) => (
              <Select value={networkId} disabled={!networks.length} onValueChange={(v) => { setNetwork(v); if (vpn) setTyped((t) => ({ ...t, networks: [] })); recheck() }}>
                <SelectTrigger {...props} className="w-full"><SelectValue placeholder="Choose a network" /></SelectTrigger>
                <SelectContent>{networks.map((n) => <SelectItem key={n.id} value={n.externalId!}>{networkName(n)}</SelectItem>)}</SelectContent>
              </Select>
            )}
          </Field>
        )}
        {needsPublic && allPublic.error && !allPublic.data ? <LoadError subject="public networks" error={allPublic.error} retry={allPublic.refetch} /> : needsPublic && (publicNetworks.length !== 1 || problem("publicNetworkId")) && (
          <Field id="app-publicNetworkId" label="Public network" problem={problem("publicNetworkId")}
            help={publicNetworks.length ? "The app gets its public address from it." : "This project has no public network here. Ask your operator for one."}>
            {(props) => (
              <Select value={publicNetworkId} disabled={!publicNetworks.length} onValueChange={(v) => { setPublic(v); recheck() }}>
                <SelectTrigger {...props} className="w-full"><SelectValue placeholder="Choose a public network" /></SelectTrigger>
                <SelectContent>{publicNetworks.map((n) => <SelectItem key={n.id} value={n.id}>{n.name ?? n.id}</SelectItem>)}</SelectContent>
              </Select>
            )}
          </Field>
        )}
        {named && (
          <div className="grid gap-1">
            <div className="flex items-center gap-2">
              <Checkbox id="app-cloudName" checked={cloudName} aria-describedby="app-cloudName-help" onCheckedChange={(v) => { setCloudName(v === true); recheck() }} />
              <Label htmlFor="app-cloudName">Use a name of this cloud</Label>
            </div>
            <p id="app-cloudName-help" className="text-xs text-muted-foreground">For when you have no domain of your own. The app gets a name that ends in {cloudEnding}, and you have no DNS record to add.</p>
          </div>
        )}
        <AppFields fields={fields} problems={visible} tailscale={tailscale} vpnCheck={vpnCheck} redirect={external && <RedirectAddress uri={redirectUri} />} onChoice={recheck}
          onChange={(key, value) => setTyped((t) => ({
            ...t, [key]: value, ...(tailscale && key === "join" ? { key: "" } : {}),
            // What one provider gave, the secret first of all, is never sent to another.
            ...(headscale && key === "signIn" ? Object.fromEntries((offer.form ?? []).filter((f) => f.showIf?.key === "signIn").map((f) => [f.key, undefined])) : {}),
          }))}
          advancedProblem={sizingProblem} advanced={
            <ServerOptions pid={pid} offer={offer} vpn={vpn} scope={scope} sizes={sizes} resolved={check.data?.roles} keys={keys} keyName={keyName} problem={problem}
              onSize={(role, size) => setSizes((s) => ({ ...s, [role]: { ...s[role], ...size } }))} onKey={setKeyName} onChoice={recheck} />
          } />
        <div className="flex flex-wrap items-center gap-3">
          <Button type="submit" disabled={!scope || install.isPending}>{install.isPending ? "Installing…" : "Install"}</Button>
          <Button asChild variant="outline"><Link to={`/p/${pid}/apps`}>Cancel</Link></Button>
        </div>
        <p role="status" className="text-sm text-muted-foreground">
          {!pressed || install.isPending || install.error ? "" : check.isFetching ? "Checking the form…"
            : reviewed && tailscale ? "Review the selected networks and price, then press Install."
              : reviewed ? `Nothing is made yet. Look at the ${needsRecords ? "DNS records and the " : ""}price${items.some((i) => i.replace?.length) ? ", choose whether to replace what stands there" : ""}, then press Install.` : ""}
        </p>
      </div>

      <aside className="grid min-w-0 gap-5" aria-label="Summary">
        <Made pid={pid} offer={offer} scope={scope} sizes={check.data?.order === order ? check.data.roles : []} publicNetworkId={publicNetworkId} publicName={publicNetworks.find((n) => n.id === publicNetworkId)?.name} />
        {!needsRecords && check.error && <p role="alert" className="text-destructive-text">{check.error.message}</p>}
        {(needsRecords || items.length > 0) && <section className="grid gap-3 border bg-card p-4 text-sm" aria-labelledby="app-dns" aria-busy={check.isFetching}>
          <h2 id="app-dns" className="font-semibold">{tailscale ? "Network prerequisites" : "DNS records and certificate"}</h2>
          {needsRecords && check.error && <p role="alert" className="text-destructive-text">{check.error.message}</p>}
          <Records items={items} agreed={agreement} cloudName={cloudName} checked={current}
            onAgree={(item, yes) => setAgreed((a) => ({ ...a, [item.id]: yes ? JSON.stringify(item.replace) : "" }))} />
        </section>}
      </aside>
    </form>
  )
}

// Every record the install needs: the ones the portal writes, and the ones that are left to the customer.
function Records({ items, agreed, cloudName, checked, onAgree }: {
  items: TodoItem[]; agreed: Record<string, unknown>; cloudName: boolean; checked: boolean; onAgree: (item: TodoItem, yes: boolean) => void
}) {
  const written = items.filter((i) => i.state === "READY")
  const open = items.filter((i) => i.state !== "READY")
  if (!items.length) {
    return <p className="text-muted-foreground">{cloudName ? "The name of this cloud comes with its record. There is nothing for you to add."
      : checked ? "No record is known yet, or the app needs none." : "They are listed here once the form is filled in."}</p>
  }
  return (
    <>
      {written.length > 0 && (
        <div className="grid gap-2">
          <p>Done for you:</p>
          <ul className="grid gap-2">
            {written.map((i) => (
              <li key={i.id} className="wrap-anywhere">
                <span className="font-medium">{i.title}</span>
                {i.values?.filter((v) => v.label === "Value").map((v) => <span key={v.value} className="block text-muted-foreground">{v.value}</span>)}
                {i.message && <span className="block text-muted-foreground">{i.message}</span>}
              </li>
            ))}
          </ul>
        </div>
      )}
      {open.length > 0 && (
        <TodoItems items={open} extra={(i) => i.replace?.length ? (
          <div className="grid gap-1">
            <div className="flex items-center gap-2">
              <Checkbox id={`app-replace-${i.id}`} checked={!!agreed[i.id]} aria-describedby={`app-replace-${i.id}-help`} onCheckedChange={(v) => onAgree(i, v === true)} />
              <Label htmlFor={`app-replace-${i.id}`}>Replace<span className="sr-only"> the {i.title}</span></Label>
            </div>
            <p id={`app-replace-${i.id}-help`} className="text-xs text-muted-foreground">
              {agreed[i.id] ? "What is there now is replaced during the install." : "Without this the record stays as it is and becomes a to-do item of the app."}
            </p>
          </div>
        ) : null} />
      )}
    </>
  )
}

type Sizes = Record<string, { flavorId?: string; diskGiB?: string }>
type Scope = { serviceId: string; region: string } | undefined

// The flavors that are large enough for a role, the smallest first.
function useRoleFlavors(pid: string, scope: Scope) {
  const query = useBulkAction<Flavor>(pid, scope, "LIST_FLAVORS")
  const fitting = (role: AppOffer["roles"][number]) => (query.data ?? [])
    .filter((f) => f.externalId && !gpuFromFlavor(f.data?.extra_specs) && (f.data?.vcpus ?? 0) >= role.size.vcpu && (f.data?.ram ?? 0) >= role.size.memoryMiB)
    .sort((a, b) => (a.data?.vcpus ?? 0) - (b.data?.vcpus ?? 0) || (a.data?.ram ?? 0) - (b.data?.ram ?? 0) || (a.data?.disk ?? 0) - (b.data?.disk ?? 0) || a.externalId!.localeCompare(b.externalId!))
  return { fitting, query }
}
const flavorLabel = (f: Flavor) => `${f.data?.name ?? f.externalId}, ${f.data?.vcpus} vCPU · ${fmtMiB(f.data?.ram)}`

function ServerOptions({ pid, offer, vpn, scope, sizes, resolved, keys, keyName, problem, onSize, onKey, onChoice }: {
  pid: string; offer: AppOffer; vpn: boolean; scope: Scope; sizes: Sizes; resolved?: AppSize[]; keys: string[]; keyName: string; problem: (field: string) => string | undefined
  onSize: (role: string, size: Sizes[string]) => void; onKey: (name: string) => void; onChoice: () => void
}) {
  const { fitting, query } = useRoleFlavors(pid, scope)
  const unread = query.error && !query.data ? query.error : undefined
  return (
    <>
      {unread && <LoadError subject="sizes" error={unread} retry={query.refetch} />}
      {offer.roles.map((r) => {
        const list = fitting(r)
        const size = resolved?.find((s) => s.name === r.name)
        const least = size?.minDiskGiB ?? r.size.diskGiB
        return (
          <fieldset key={r.name} className="grid gap-4 sm:grid-cols-2">
            <legend className="mb-2 text-sm text-muted-foreground">Server{offer.roles.length > 1 && ` ${r.name}`}</legend>
            <Field id={`app-roles.${r.name}.flavorId`} label={`Size of ${r.name}`} problem={problem(`roles.${r.name}.flavorId`)}>
              {(props) => (
                <Select value={sizes[r.name]?.flavorId ?? size?.flavorId ?? ""} onValueChange={(flavorId) => { onSize(r.name, { flavorId }); onChoice() }}>
                  <SelectTrigger {...props} className="w-full"><SelectValue placeholder={list.length || unread ? "The smallest that fits" : "No size is large enough"} /></SelectTrigger>
                  <SelectContent>{list.map((f) => <SelectItem key={f.externalId} value={f.externalId!}>{flavorLabel(f)}</SelectItem>)}</SelectContent>
                </Select>
              )}
            </Field>
            <Field id={`app-roles.${r.name}.diskGiB`} label={`Disk of ${r.name} (GiB)`} help={`At least ${least} GiB.`} problem={problem(`roles.${r.name}.diskGiB`)}>
              {(props) => <Input {...props} type="number" min={least} value={sizes[r.name]?.diskGiB ?? least} onChange={(e) => onSize(r.name, { diskGiB: e.target.value })} />}
            </Field>
          </fieldset>
        )
      })}
      {!vpn && <Field id="app-keyName" label="SSH key" optional problem={problem("keyName")}
        help="To log in to the server yourself. The app does not open SSH: add a security group that does.">
        {(props) => (
          <Select value={keyName || "none"} onValueChange={(v) => { onKey(v === "none" ? "" : v); onChoice() }}>
            <SelectTrigger {...props} className="w-full"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value="none">No SSH key</SelectItem>
              {keys.map((k) => <SelectItem key={k} value={k}>{k}</SelectItem>)}
            </SelectContent>
          </Select>
        )}
      </Field>}
    </>
  )
}

// What the install makes and what that costs a month, as the API rates it. sizes: what the API would order, by its last check.
function Made({ pid, offer, scope, sizes, publicNetworkId, publicName }: {
  pid: string; offer: AppOffer; scope: Scope; sizes: AppSize[]; publicNetworkId: string; publicName?: string
}) {
  const flavors = useBulkAction<Flavor>(pid, scope, "LIST_FLAVORS").data ?? []
  const lines = offer.roles.flatMap((r): { label: string; resource?: BillingResource }[] => {
    const size = sizes.find((s) => s.name === r.name)
    const flavor = size && flavors.find((f) => f.externalId === size.flavorId)
    const storage = size?.storage
    return [
      { label: `Server${offer.roles.length > 1 ? ` ${r.name}` : ""}${flavor ? `, ${flavorLabel(flavor)}` : ""}`, resource: flavor && flavorBillingResource(flavor) },
      { label: size ? `Disk, ${size.diskGiB} GiB` : "Disk", resource: storage ? volumeBillingResource(`disk:${r.name}`, size.diskGiB, { name: storage.profile, extra_specs: { class: storage.class } }, storage.profile, true) : undefined },
      ...(r.public ? [{ label: "Public address", resource: {
        resourceId: `address:${r.name}`, resourceType: "floating_ip" as const, values: { status: "ACTIVE", floating_network_id: publicNetworkId, display_name: publicName ?? "" },
      } }] : []),
    ]
  })
  const resources = lines.flatMap((l) => (l.resource ? [l.resource] : []))
  const ids = resources.map((r) => r.resourceId)
  const prices = usePricePreview(pid, scope, [...new Map(resources.map((r) => [r.resourceId, r])).values()])
  const price = (l: (typeof lines)[number]) => (l.resource ? monthlyPrice(prices.data?.get(l.resource.resourceId)) : undefined)
  const currency = [...(prices.data?.values() ?? [])].find((p) => p.currency)?.currency
  const failure = priceError(prices, ids)
  // A sum without one of the servers or disks would read as the whole price.
  const total = !failure && !pricesPending(prices, ids) && lines.every((l) => l.resource && (l.resource.resourceType === "floating_ip" || price(l) !== undefined))
    ? lines.reduce((sum, l) => sum + (price(l) ?? 0), 0) : undefined
  return (
    <section className="grid gap-3 border bg-card p-4 text-sm" aria-labelledby="app-made">
      <h2 id="app-made" className="font-semibold">What will be made</h2>
      <ul className="grid gap-2">
        {lines.map((l, i) => (
          <li key={i} className="flex justify-between gap-3">
            <span>{l.label}</span>
            {price(l) !== undefined && <span className="shrink-0 font-mono text-[0.8125rem]">{fmtMoney(price(l), currency)} /mo</span>}
          </li>
        ))}
      </ul>
      {total !== undefined && <p className="flex justify-between gap-3 border-t pt-3 font-medium"><span>Total</span><span className="font-mono text-[0.8125rem]">{fmtMoney(total, currency)} /mo</span></p>}
      {failure && <p className="text-destructive-text">The price could not be read: {failure}</p>}
      {lines.some((l) => !l.resource) && (
        <p className="text-muted-foreground">
          {sizes.some((s) => !s.storage) ? "The price of the disk depends on where the server is placed, so there is no sum before the install." : "The sum shows when the sizes are known."}
        </p>
      )}
      <p className="text-xs text-muted-foreground">Before tax. The app itself costs nothing.</p>
    </section>
  )
}
