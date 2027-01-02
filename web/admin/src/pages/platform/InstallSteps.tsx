// InstallSteps.tsx — the four steps of the Managed services page before a run: the settings (a draft installation),
// the Proxmox identities and their two token secrets, the checks, and the review with Install. The settings come
// first because the script and the tokens belong to a saved installation (the script takes its two stores).
import { useEffect, useState } from "react"
import { Link } from "react-router-dom"
import { keepPreviousData, useMutation, useQuery, useQueryClient, type UseQueryResult } from "@tanstack/react-query"
import { toast } from "sonner"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Skeleton } from "@/components/ui/skeleton"
import { Switch } from "@/components/ui/switch"
import { Textarea } from "@/components/ui/textarea"
import { ApiError, apiFetch } from "@/lib/api"
import { useAdminMe } from "@/lib/auth"
import { githubBuildsAppsPath, githubBuildsManifestPath } from "@/lib/github-builds-return"
import { hasPermission } from "@/lib/permissions"
import { fmtDate } from "@/lib/format"
import { useAdminList } from "@/lib/hooks"
import { cn } from "@/lib/utils"
import { CheckRows, CopyBlock, ErrorNote, LINK, StepCard } from "@/pages/setup/common"
import { errMsg, fetchText, readProvider, setupStatusQuery, useClusterInfo } from "@/pages/setup/shared"
import {
  AUTOSCALE_HINT, CAPI_TOKEN, CSI_TOKEN, ENROLL_PREFIX, GROUPS, PLATFORM_KEY, GROUP_USE, PRESETS, SHARED_GIVES_UP, TOKEN_SECRET, applyPreset, attachDefault, bomAutoscales, bomBuildsThree, bomSpreadsControlPlane, bomServesPages, bomOffersFunctions, bomOffersIssuer, bomOffersPublicEdge, bomOffersRegistry, bomOffersSandboxes, bomSellsMariaDB, checkAction, controlPlaneHosts, enrollProblem, emptyForm, errCode, errProblems, formToSpec, FUNCTIONS_GIVE_UP, FUNCTION_BUILD_TRUST, PUBLIC_EDGE_DRAIN, chartAtLeast, SEPARATE_FUNCTIONS_REFUSED, gib, isConflict, mariadbCeiling, mariadbNow, mariadbOwnRoom, mariadbRoomTooLarge, placementFixed, plannedMemory, sandboxRoom, sellMariaDB, sizeVaries, specToForm, switchAutoscale, validate,
  STORE_PRESERVED, bomOffersStore, type BOM, type Check, type Form, type FunctionBuildForm, type GroupForm, type Installation, type MachineForm, type OperatorCertificate, type Plan, type Preset, type Problem, type PublicEdge, type SandboxForm, type SiteNode, type TenantProbe, type Upgrade, type UpgradePart,
} from "./model"
import { PeerFences } from "@/pages/system/PeerFences"
import { AttachChoice } from "./Tenants"
import { ManagedS3Settings } from "./ManagedS3Settings"
import { RegistrySettings } from "./RegistrySettings"
import { UpgradeEffects } from "./UpgradeEffects"
import { specToManagedS3Form, validateManagedS3, serverS3Problems, siteDomainFromUrl } from "./managedS3Form"
import { TOKEN_ORDER, priceOK, priceShown, readRegistryPrice, registryPriceRule, serverRegistryProblems } from "./registryForm"

const base = (id: string) => `/admin/platform/installations/${id}`

// ── Step 1: Settings ──────────────────────────────────────────────────────────

function Field({ id, label, hint, problems, className, ...props }: React.ComponentProps<typeof Input> & {
  id: string; label: string; hint?: string; problems: Problem[]
}) {
  const problem = problems.find((p) => p.field === id)
  const describedBy = [hint ? `${id}-hint` : "", problem ? `${id}-error` : ""].filter(Boolean).join(" ") || undefined
  return (
    <div className="grid content-start gap-1.5">
      <Label htmlFor={id}>{label}</Label>
      <Input id={id} className={cn("font-mono", className)} autoComplete="off" aria-invalid={problem ? true : undefined} aria-describedby={describedBy} {...props} />
      {hint ? <p id={`${id}-hint`} className="text-xs text-muted-foreground">{hint}</p> : null}
      {problem ? <p id={`${id}-error`} className="text-xs text-destructive">{problem.message}</p> : null}
    </div>
  )
}

function Sizes({ id, what, value, onChange, problems, disabled }: {
  id: string; what: string; value: MachineForm; onChange: (m: MachineForm) => void; problems: Problem[]; disabled?: boolean
}) {
  const set = (k: keyof MachineForm) => (e: React.ChangeEvent<HTMLInputElement>) => onChange({ ...value, [k]: e.target.value })
  const problem = problems.find((p) => p.field === `${id}-cores`)
  const input = (k: keyof MachineForm, suffix: string, label: string) => (
    <div className="grid gap-1.5">
      <Label htmlFor={`${id}-${suffix}`}>{label}</Label>
      <Input id={`${id}-${suffix}`} inputMode="numeric" value={value[k]} onChange={set(k)} disabled={disabled} aria-label={`${what}: ${label}`}
        aria-invalid={problem ? true : undefined} aria-describedby={problem ? `${id}-error` : undefined} />
    </div>
  )
  return (
    <div className="grid gap-1.5">
      <div className="grid grid-cols-3 gap-3">
        {input("cores", "cores", "Cores")}
        {input("memoryGiB", "memory", "Memory (GiB)")}
        {input("diskGiB", "disk", "Disk (GiB)")}
      </div>
      {problem ? <p id={`${id}-error`} className="text-xs text-destructive">{problem.message}</p> : null}
    </div>
  )
}

// The Proxmox nodes a group's machines go to: a checkbox per node when the cluster answered, else their names as text.
function NodePicker({ id, group, nodes, value, onChange, problems, disabled }: {
  id: string; group: string; nodes: string[]; value: string[]; onChange: (v: string[]) => void; problems: Problem[]; disabled?: boolean
}) {
  const problem = problems.find((p) => p.field === id)
  const error = problem ? <p id={`${id}-error`} className="text-xs text-destructive">{problem.message}</p> : null
  if (!nodes.length) {
    return (
      <div className="grid gap-1.5">
        <Label htmlFor={id}>Nodes</Label>
        <Input id={id} className="font-mono" value={value.join(", ")} disabled={disabled} placeholder="pve1, pve2" aria-label={`Group ${group}: nodes`}
          aria-invalid={problem ? true : undefined} aria-describedby={problem ? `${id}-error` : undefined}
          onChange={(e) => onChange(e.target.value.split(/[\s,]+/).filter(Boolean))} />
        {error}
      </div>
    )
  }
  return (
    <fieldset id={id} className="grid gap-1.5" aria-describedby={problem ? `${id}-error` : undefined}>
      <legend className="mb-1.5 text-sm font-medium">Nodes</legend>
      <div className="flex flex-wrap gap-x-4 gap-y-2">
        {nodes.map((n) => (
          <span key={n} className="flex items-center gap-2">
            <Checkbox id={`${id}-${n}`} checked={value.includes(n)} disabled={disabled} aria-label={`Group ${group}: node ${n}`}
              onCheckedChange={(on) => onChange(on ? [...value, n] : value.filter((v) => v !== n))} />
            <Label htmlFor={`${id}-${n}`} className="font-mono font-normal">{n}</Label>
          </span>
        ))}
      </div>
      {error}
    </fieldset>
  )
}

// How many machines a group has and their size: a count, or with Autoscale a minimum and a maximum. offered: the release
// has the autoscaler; without it a switch that is on can only be turned off.
type AutoscaleSite = { offered: boolean; installation?: Installation; live?: Installation["live"] }
function GroupMachines({ id, group, value, onChange, problems, disabled, site }: {
  id: string; group: string; value: GroupForm; onChange: (next: Partial<GroupForm>) => void; problems: Problem[]; disabled?: boolean; site: AutoscaleSite
}) {
  const on = value.autoscale
  const running = site.live?.groups?.[group]
  const field = (k: "count" | "min" | "max", label: string, name: string) => (
    <Field id={`${id}-${k}`} label={label} aria-label={`Group ${group}: ${name}`} inputMode="numeric" value={value[k]} onChange={(e) => onChange({ [k]: e.target.value })} disabled={disabled} problems={problems} />
  )
  return (
    <>
      <div className="flex items-start gap-3">
        <Switch id={`${id}-autoscale`} className="mt-0.5" checked={on} disabled={disabled || (!site.offered && !on)} aria-label={`Group ${group}: autoscale`} aria-describedby={`${id}-autoscale-hint`}
          onCheckedChange={(v) => onChange(switchAutoscale(value, v, group, site.installation, site.live))} />
        <div className="grid gap-1">
          <Label htmlFor={`${id}-autoscale`}>Autoscale</Label>
          <p id={`${id}-autoscale-hint`} className="text-xs text-muted-foreground">
            {on ? `Machines are added when pods do not fit and removed when they are not needed. The minimum is at least one machine per chosen node; addresses and memory are checked at the maximum, and the memory is held for the group. ${AUTOSCALE_HINT[group] ?? ""}`
              : sizeVaries(group, site.installation)
                ? `${running === undefined ? "How many machines run now was not read: enter the count yourself." : `${running} run now.`} Machines above the count are drained and removed; Cluster API chooses them, whatever runs there.${group === "sandbox" ? " A running sandbox on a removed machine is lost." : ""}`
                : site.offered ? "Off: the group keeps the count below." : "Needs a release whose cluster chart is 0.2.0 or newer."}
          </p>
        </div>
      </div>
      <div className={cn("grid gap-3", on ? "sm:grid-cols-[8rem_8rem_1fr]" : "sm:grid-cols-[8rem_1fr]")}>
        {on ? <>{field("min", "Minimum", "minimum")}{field("max", "Maximum", "maximum")}</> : field("count", "Machines", "machines")}
        <Sizes id={id} what={`Group ${group}`} value={value} onChange={onChange} problems={problems} disabled={disabled} />
      </div>
    </>
  )
}

// The nodes of the provider with their memory in MiB, as the connection test reads it: free is what Proxmox reports as
// not in use now (0 and 0 for a node that did not report it).
function useSiteNodes(serviceId: string): SiteNode[] {
  const cluster = useClusterInfo(serviceId)
  return (cluster.data?.nodes ?? []).map((n) => ({ node: n.node, maxMiB: Math.floor((n.maxmem ?? 0) / 2 ** 20), freeMiB: Math.floor(Math.max(0, (n.maxmem ?? 0) - (n.mem ?? 0)) / 2 ** 20) }))
}

const H3 = ({ children }: { children: React.ReactNode }) => <h3 className="border-b pb-1 text-sm font-semibold">{children}</h3>

// The internal CA PEM (public) goes straight into a file, as the sandbox certificate does.
function downloadGatewayCA(name: string, ca: string) {
  const url = URL.createObjectURL(new Blob([ca], { type: "application/x-pem-file" }))
  const a = document.createElement("a")
  a.href = url
  a.download = `${name}-s3-gateway-ca.crt`
  a.click()
  URL.revokeObjectURL(url)
}

// The operator's certificate of sandbox-proxy (PUT …/certificates/sandbox) or of the public function proxy
// (functions-public): what the stored one says, and an upload that replaces it. The API checks it against
// *.<the saved domain> and keeps the served one when it refuses; the key is sent once and not kept on this page.
function SandboxCertificate({ installationId, stored, canManage, use = "sandbox" }: { installationId: string; stored?: OperatorCertificate; canManage: boolean; use?: "sandbox" | "functions-public" }) {
  const open = use === "functions-public", id = open ? "sbxFnEdgeCert" : "sbxCert"
  const qc = useQueryClient()
  const [chain, setChain] = useState("")
  const [key, setKey] = useState("")
  const [sending, setSending] = useState(false)
  const [error, setError] = useState<unknown>(null)
  // Not a useMutation: the mutation cache would hold the key for minutes after the upload.
  const upload = async () => {
    setSending(true)
    setError(null)
    try {
      await apiFetch(`${base(installationId)}/certificates/${use}`, { method: "PUT", body: { certificate: chain, privateKey: key } })
      toast.success("Certificate stored. The next apply serves it.")
      void qc.invalidateQueries({ queryKey: PLATFORM_KEY }) // not awaited: the key does not stay on the page for it
    } catch (e) {
      setError(e)
    } finally { // also after a refusal
      setChain("")
      setKey("")
      setSending(false)
    }
  }
  return (
    <div className="grid gap-3 border p-3" role="group" aria-label={open ? "Public wildcard certificate" : "Your certificate"} data-unsaved={!!(chain || key) || undefined}>
      <p className="text-sm" aria-label="Stored certificate">
        {stored
          ? <>Stored: <span className="font-mono">{stored.dnsNames.join(", ")}</span>, issued by {stored.issuer}, valid until {fmtDate(stored.notAfter)}. Fingerprint <span className="font-mono">{stored.fingerprint.slice(0, 16)}</span>.</>
          : "No certificate of yours is stored."}
      </p>
      <div className="grid gap-4 sm:grid-cols-2">
        <div className="grid content-start gap-1.5">
          <Label htmlFor={`${id}Chain`}>Certificate chain (PEM)</Label>
          <Textarea id={`${id}Chain`} className="font-mono text-xs" rows={5} spellCheck={false} value={chain} onChange={(e) => setChain(e.target.value)} disabled={!canManage}
            placeholder="-----BEGIN CERTIFICATE-----" aria-describedby={`${id}Chain-hint`} />
          <p id={`${id}Chain-hint`} className="text-xs text-muted-foreground">The server&apos;s certificate for *.&lt;domain&gt; first, then its intermediates.</p>
        </div>
        <div className="grid content-start gap-1.5">
          <Label htmlFor={`${id}Key`}>Private key (PEM, no passphrase)</Label>
          <Textarea id={`${id}Key`} className="font-mono text-xs" rows={5} spellCheck={false} autoComplete="off" data-1p-ignore data-lpignore="true" value={key}
            onChange={(e) => setKey(e.target.value)} disabled={!canManage} placeholder="-----BEGIN PRIVATE KEY-----" aria-describedby={`${id}Key-hint`} />
          <p id={`${id}Key-hint`} className="text-xs text-muted-foreground">Sent once and stored sealed. It reaches only the Secret {open ? "the public proxy" : "sandbox-proxy"} mounts on the system machines. Both fields are emptied after each try: paste both again after a refusal.</p>
        </div>
      </div>
      <ErrorNote title="The certificate was not stored" error={error} />
      <div>
        <Button variant="outline" disabled={!canManage || sending || !chain.trim() || !key.trim()} onClick={() => void upload()}>
          {sending ? "Storing…" : stored ? "Replace the certificate" : "Store the certificate"}
        </Button>
      </div>
    </div>
  )
}

// The public address of functions (spec.sandbox.functions.publicEdge): both fields or neither. saved is what the API
// checks an upload against, built what a run made. Who may use it is set on the provider's page, never here.
function PublicEdgeSettings({ value, saved, built, providerId, onChange, problems, canManage, installationId, certificate, lbRange }: {
  value?: PublicEdge; saved?: PublicEdge; built?: PublicEdge; providerId?: string; onChange: (v?: PublicEdge) => void; problems: Problem[]; canManage: boolean
  installationId?: string; certificate?: OperatorCertificate; lbRange: string
}) {
  const set = (k: keyof PublicEdge) => (e: React.ChangeEvent<HTMLInputElement>) => {
    const next = { domain: "", address: "", ...value, [k]: e.target.value }
    onChange(next.domain || next.address ? next : undefined)
  }
  const domain = value?.domain.trim().toLowerCase(), zone = domain || "<domain>"
  return (
    <section className="grid gap-3 border p-3" aria-label="Public function address">
      <p className="text-sm font-medium">Public function address (optional)</p>
      <p className="text-sm text-muted-foreground">
        A second proxy, with its own address and certificate, serves public functions to the Internet at https://&lt;name&gt;-&lt;6 hex&gt;.{zone}. Leave both fields empty for none.
        Building it makes no function public: after the apply you switch Public function access on and name the projects on the sandbox provider&apos;s page.
      </p>
      <div className="grid gap-4 sm:grid-cols-2">
        <Field id="sbxFnEdgeDomain" label="Public function domain" value={value?.domain ?? ""} onChange={set("domain")} disabled={!canManage} problems={problems} placeholder="fn.example.org"
          hint="A DNS zone used for nothing else, apart from the sandbox domain. Without “*.”." />
        <Field id="sbxFnEdgeAddress" label="Internal address (VIP)" value={value?.address ?? ""} onChange={set("address")} disabled={!canManage} problems={problems}
          hint={`A free address of the load balancer range${lbRange.trim() ? ` ${lbRange.trim()}` : ""}, which the platform cluster gives the proxy. Behind NAT this is not the Internet address in your DNS.`} />
      </div>
      {value ? (
        <>
          <ol aria-label="Before you apply" className="list-decimal space-y-1 pl-5 text-sm">
            <li>In public DNS add a wildcard A record <span className="font-mono">*.{zone}</span> with the site&apos;s Internet (WAN) address. Keep it DNS only, with no CDN or proxy in front.</li>
            <li>Behind NAT, forward TCP 443 of the WAN address to <span className="font-mono">{value.address.trim() || "the internal address"}</span> and keep the callers&apos; source addresses. Never forward the sandbox proxy address. Without NAT the two addresses are the same.</li>
            <li>Keep two machines of the group <span className="font-mono">system</span> ready. Each runs one copy of the proxy.</li>
            <li>Save the settings, then store a publicly trusted certificate for <span className="font-mono">*.{zone}</span> below. Then Check and Apply.</li>
          </ol>
          {installationId && saved && saved.domain === domain ? (
            <>
              <SandboxCertificate use="functions-public" installationId={installationId} stored={certificate} canManage={canManage} />
              <p className="text-xs text-muted-foreground">
                ProxCloud does not renew this wildcard. Before it expires, store the new one here, then Check and Apply. Certificates of customers&apos; own domains renew by themselves.
              </p>
            </>
          ) : <p className="text-xs text-muted-foreground">Save the settings first: the certificate is checked against the saved domain.</p>}
        </>
      ) : null}
      {built ? (
        <div className="grid gap-1 text-sm" role="note" aria-label="Built public function address">
          <p>
            A run built <span className="font-mono">*.{built.domain}</span> at <span className="font-mono">{built.address}</span>.
            {providerId ? <> Public function access and its projects are in the Functions group of <Link to={`/system/cloud-providers/${providerId}`} className="underline underline-offset-4">the sandbox provider&apos;s page</Link>.</> : null}
          </p>
          <p className="text-muted-foreground">To change it or take it away, end its use first. {PUBLIC_EDGE_DRAIN}</p>
        </div>
      ) : null}
    </section>
  )
}

export function GitHubBuildSettings({ value, onChange, canManage, canEnable, buildpacksOffered, ready, installationId, dirty, problems }: {
  value?: FunctionBuildForm; onChange: (v: FunctionBuildForm) => void; canManage: boolean; canEnable: boolean; buildpacksOffered: boolean
  ready: boolean; installationId?: string; dirty: boolean; problems: Problem[]
}) {
  const { data: me } = useAdminMe()
  const qc = useQueryClient()
  const canRead = !!me && hasPermission(me.permissions, "admin:integration:read")
  const canRegister = canManage && !!me && hasPermission(me.permissions, "admin:integration:manage")
  const apps = useAdminList<{ id: string; config: { purpose: string; slug: string } }>(githubBuildsAppsPath, canRead)
  const app = apps.data?.data?.find((row) => row.config?.purpose === "builds")
  const [manual, setManual] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState("")
  const current = value ?? { enabled: false, acknowledgeSharedNode: false, mirrors: null, buildpacks: false }
  const consent = current.enabled && current.acknowledgeSharedNode
  const start = async () => {
    if (!installationId) return
    setBusy(true)
    setError("")
    try {
      const { manifest, state } = await apiFetch<{ manifest: object; state: string }>(githubBuildsManifestPath(installationId), { method: "POST" })
      const form = document.createElement("form")
      form.method = "POST"
      form.action = `https://github.com/settings/apps/new?${new URLSearchParams({ state })}`
      const field = document.createElement("input")
      field.type = "hidden"
      field.name = "manifest"
      field.value = JSON.stringify(manifest)
      form.append(field)
      document.body.append(form)
      form.submit()
      form.remove()
    } catch (e) {
      setError(errMsg(e))
      setBusy(false)
      void qc.invalidateQueries({ queryKey: ["admin-list", githubBuildsAppsPath] })
    }
  }
  const register = async (e: React.FormEvent<HTMLFormElement>) => {
    e.preventDefault()
    const form = e.currentTarget
    const fields = new FormData(form)
    setBusy(true)
    setError("")
    try {
      await apiFetch("/admin/integrations", { method: "POST", body: {
        thirdParty: "GitHubApp",
        config: { purpose: "builds", appId: Number(fields.get("appId")), clientId: fields.get("clientId"), slug: fields.get("slug") },
        secret: { clientSecret: fields.get("clientSecret"), privateKey: fields.get("privateKey") },
      } })
      form.reset()
      setManual(false)
      toast.success("GitHub App registered. Save consent and review Apply to enable builds at this location.")
    } catch (e) {
      setError(e instanceof ApiError && e.status === 409 ? "A builds App is already registered." : "Could not register the builds App. Check its identity, private key and read-only permissions.")
    } finally {
      setBusy(false)
      void qc.invalidateQueries({ queryKey: ["admin-list", githubBuildsAppsPath] })
    }
  }
  const consentProblem = problems.find((p) => p.field === "sbxFnBuilds")
  return (
    <section aria-labelledby="sbxFnBuilds-title" className="space-y-2 border p-3">
      <h4 id="sbxFnBuilds-title" className="text-sm font-medium">GitHub Builds</h4>
      <p id="sbxFnBuilds-hint" className="text-sm text-muted-foreground">{FUNCTION_BUILD_TRUST} Dockerfile builds run customer code as root inside gVisor and have internet access.</p>
      <div className="flex items-start gap-2">
        <Checkbox id="sbxFnBuilds" checked={consent} disabled={!canManage || (!canEnable && !current.enabled)}
          aria-describedby={consentProblem ? "sbxFnBuilds-hint sbxFnBuilds-error" : "sbxFnBuilds-hint"}
          onCheckedChange={(v) => onChange({ ...current, enabled: v === true, acknowledgeSharedNode: v === true, buildpacks: v === true && current.buildpacks })} />
        <Label htmlFor="sbxFnBuilds">I accept this risk and allow GitHub builds at this location</Label>
      </div>
      {consentProblem ? <p id="sbxFnBuilds-error" className="text-xs text-destructive">{consentProblem.message}</p> : null}
      {!canEnable && !current.enabled ? <p className="text-xs text-muted-foreground">Enabling builds requires the project registry and a release with sandbox chart 0.3.1 or newer and the pinned fetch helper.</p> : null}
      {consent && canEnable && <>
        <div className="flex items-start gap-2">
          <Checkbox id="sbxFnBuildpacks" checked={current.buildpacks} disabled={!canManage || (!buildpacksOffered && !current.buildpacks)}
            aria-describedby="sbxFnBuildpacks-hint" onCheckedChange={(v) => onChange({ ...current, buildpacks: v === true })} />
          <Label htmlFor="sbxFnBuildpacks">Allow Buildpacks (no Dockerfile)</Label>
        </div>
        <p id="sbxFnBuildpacks-hint" className="text-xs text-muted-foreground">
          Buildpacks run untrusted dependency hooks under gVisor with the existing limited egress fence (not HTTPS-only).
          {!buildpacksOffered && " Enabling Buildpacks requires a platform release with both Buildpacks images pinned. Upgrade before enabling."}
        </p>
      </>}
      <Field id="sbxFnMirrors" label="Registry mirrors (optional)" value={current.mirrors ?? "mirror.gcr.io"} problems={problems}
        disabled={!canManage || !current.enabled} onChange={(e) => onChange({ ...current, mirrors: e.target.value })}
        hint="Comma-separated DNS names. A mirror can see requested image names. Clear the field to disable mirrors." />
      <p className="text-sm" role="status">{app ? `Builds App registered: ${app.config.slug}.` : !canRead || apps.isError ? "Builds App status unavailable." : apps.isPending ? "Reading builds App status…" : "No builds App registered."}</p>
      <p className="text-sm text-muted-foreground">{ready ? "The last Apply passed the build isolation probe." : "This location has no successful build isolation probe for its current Apply."} Registration is shared across locations and never enables builds. Save settings, run Check and review Apply for this location. If Apply fails, retry without registering again.</p>
      {canRegister && !app ? <div className="flex flex-wrap gap-2">
        <Button type="button" variant="outline" disabled={busy || !installationId || dirty} onClick={() => void start()}>Create GitHub App</Button>
        <Button type="button" variant="outline" disabled={busy} onClick={() => { setManual(!manual); setError("") }}>Use an App I have</Button>
        {!installationId || dirty ? <p className="w-full text-xs text-muted-foreground">Save your settings before leaving for GitHub.</p> : null}
      </div> : null}
      {canRegister && !app && manual ? (
        <form className="grid gap-2" autoComplete="off" onSubmit={(e) => void register(e)}>
          <Field id="sbxAppID" name="appId" label="App ID" type="number" min="1" max={Number.MAX_SAFE_INTEGER} required problems={[]} disabled={busy} />
          <Field id="sbxAppClientID" name="clientId" label="Client ID" required problems={[]} disabled={busy} />
          <Field id="sbxAppSlug" name="slug" label="App slug" required problems={[]} disabled={busy} />
          <Field id="sbxAppSecret" name="clientSecret" label="Client secret" type="password" autoComplete="new-password" required problems={[]} disabled={busy} />
          <Label htmlFor="sbxAppKey">Private key (PEM)</Label>
          <Textarea id="sbxAppKey" name="privateKey" required disabled={busy} spellCheck={false} />
          <Button type="submit" variant="outline" className="justify-self-start" disabled={busy}>Register existing App</Button>
        </form>
      ) : null}
      {error ? <p role="alert" className="text-sm text-destructive">{error}</p> : null}
    </section>
  )
}

// The Sandboxes block of the settings: off, a node group of the platform cluster, or a cluster of its own. built is
// what a run made (status.sandbox): from then on the placement only goes to Off, and the range and the proxy address
// stay. Shown only for a release whose BOM has the sandbox chart, or when the stored settings already hold a block.
// functionsOffered: the BOM pins a sandbox chart with the function objects, or the stored block already names
// functions; without it nothing of functions is on the page and nothing of them is sent.
function SandboxSettings({ value, onChange, nodes, problems, canManage, built, schedulerOff, functionsOffered, importsOffered, registryEnabled, buildsOffered, buildpacksOffered, buildsReady, draftDirty, installationId, certificate, autoscale, publicEdge }: {
  value: SandboxForm; onChange: (v: SandboxForm) => void; nodes: string[]; problems: Problem[]; canManage: boolean
  built?: NonNullable<Installation["status"]["sandbox"]>; schedulerOff: boolean; functionsOffered: boolean; importsOffered: boolean; registryEnabled: boolean
  buildsOffered: boolean; buildpacksOffered: boolean; buildsReady: boolean; draftDirty: boolean; installationId?: string; certificate?: OperatorCertificate; autoscale: AutoscaleSite
  publicEdge?: Pick<React.ComponentProps<typeof PublicEdgeSettings>, "saved" | "providerId" | "certificate" | "lbRange"> // absent: the release has no public function proxy
}) {
  const on = value.placement === "shared" || value.placement === "separate"
  const set = (next: Partial<SandboxForm>) => onChange({ ...value, ...next })
  const text = (k: "nodeRange" | "proxyAddress" | "domain" | "dns") => (e: React.ChangeEvent<HTMLInputElement>) => set({ [k]: e.target.value })
  const choice = (placement: SandboxForm["placement"], title: string, body: string) => (
    <label className="flex items-start gap-2 text-sm">
      <input type="radio" name="pf-sandbox-placement" className="mt-1" disabled={!canManage || (!!built && placement !== "off" && placement !== built.placement)}
        checked={value.placement === placement || (placement === "off" && value.placement === "")}
        // The Functions tick was made under the text of one placement: another placement clears it. A built placement
        // only goes to Off and back, where the text is the same, so there the tick stays (a cleared one would be saved as off).
        onChange={() => set({ placement, accept: false, functions: { ...value.functions, enabled: !!built && value.functions.enabled } })} />
      <span><span className="font-medium">{title}.</span> {body}</span>
    </label>
  )
  const machines = (id: string, group: string, key: "machines" | "system") => {
    const g = value[key]
    const setGroup = (next: Partial<typeof g>) => set({ [key]: { ...g, ...next } })
    return (
      <div className="grid gap-3 border p-3" role="group" aria-label={`Group ${group}`}>
        <p className="text-sm">
          <span className="font-mono font-medium">{group}</span>{" "}
          <span className="text-muted-foreground">{key === "machines" ? "runs the sandboxes, and nothing else" : "runs sandbox-proxy and the sandbox controller, never on a machine that runs a sandbox"}</span>
        </p>
        <NodePicker id={`${id}-nodes`} group={group} nodes={nodes} value={g.nodes} onChange={(v) => setGroup({ nodes: v })} problems={problems} disabled={!canManage} />
        <GroupMachines id={id} group={group} value={g} onChange={setGroup} problems={problems} disabled={!canManage} site={autoscale} />
        {key === "machines" && sandboxRoom(g.cores) ? <p className="text-xs text-muted-foreground">{sandboxRoom(g.cores)}</p> : null}
      </div>
    )
  }
  const acceptProblem = problems.find((p) => p.field === "sbxAccept")
  const fn = value.functions
  const setFn = (next: Partial<SandboxForm["functions"]>) => set({ functions: { ...fn, ...next } })
  const caProblem = problems.find((p) => p.field === "sbxFnCa")
  const separateProblem = problems.find((p) => p.field === "sbxFunctions")
  return (
    <>
      <H3>Sandboxes</H3>
      <p className="text-sm text-muted-foreground">
        Optional. Short-lived, isolated environments for tenants (gVisor), with the E2B-compatible API. The install builds the machines and registers a sandbox
        provider that stays disabled: you set it live on its page under Cloud providers once its release gates hold.
      </p>
      <fieldset className="grid content-start gap-1.5">
        <legend className="mb-1.5 text-sm font-medium">Where sandboxes run</legend>
        {choice("off", "Off", built ? "The next apply deletes the sandbox machines and with them every running sandbox. Disable the sandbox provider first: the save is refused while it is live." : "No sandbox machine is built.")}
        {choice("shared", "Shared node group", "A node group of the platform cluster, beside every tenant's control plane and database. For a site with one operator and no outside tenants, or too little memory for a second control plane. Read what it gives up below.")}
        {choice("separate", "Separate sandbox cluster", "A cluster of its own, pc-sandbox: its control plane runs as pods on the kamaji group (about 0.6 GiB), with a system machine for sandbox-proxy. An upgrade that replaces machines is refused while it exists: switch sandboxes off, upgrade, then on again.")}
      </fieldset>
      {built ? <p className="text-xs text-muted-foreground">A run built placement {built.placement}: it changes only to Off, and the range and the proxy address stay as they are.</p> : null}
      {on ? (
        <>
          {machines("sbx", "sandbox", "machines")}
          {value.placement === "separate" ? machines("sbxsys", "sandbox-system", "system") : null}
          <div className="grid gap-4 sm:grid-cols-2">
            <Field id="sbxRange" label="Sandbox range" value={value.nodeRange} onChange={text("nodeRange")} disabled={!canManage || !!built} problems={problems} placeholder="10.90.0.64/28"
              hint="Addresses of the sandbox machines: one network inside the platform network, as a CIDR, apart from the node range and the load balancer range. Each sandbox machine's firewall pins it to its address here." />
            <Field id="sbxProxy" label="Proxy address" value={value.proxyAddress} onChange={text("proxyAddress")} disabled={!canManage || !!built} problems={problems} placeholder={value.placement === "shared" ? "10.90.0.151" : "10.90.0.90"}
              hint={value.placement === "shared" ? "Where sandbox-proxy answers: one free address of the load balancer range." : "Where sandbox-proxy answers: a free address of the platform network outside every range; the sandbox cluster announces it."} />
            <Field id="sbxDomain" label="Sandbox domain" value={value.domain} onChange={text("domain")} disabled={!canManage} problems={problems} placeholder="sbx.example.org"
              hint="A sandbox answers at https://<port>-<id>.<domain>: point *.<domain> at the proxy address in your DNS." />
            <Field id="sbxDns" label="DNS servers of the sandbox machines (optional)" value={value.dns} onChange={text("dns")} disabled={!canManage} problems={problems}
              hint="Use up to three DNS servers outside the Proxmox management networks, tenant pool and blocked networks. Leave empty to use the platform DNS servers." />
          </div>
          <fieldset className="grid content-start gap-1.5">
            <legend className="mb-1.5 text-sm font-medium">Certificate of sandbox-proxy</legend>
            {([
              ["selfsigned", "Self-signed", `the run makes a certificate for *.${value.domain.trim() || "<domain>"} and keeps its key sealed. Clients add it to their trust store; it is offered for download once the platform is ready.`],
              ["secret", "Yours", "a certificate for *.<domain> you store below, from an issuer your clients trust. The save is refused until one is stored, and each apply checks it again. Replacing it needs an apply and no restart: sandboxes keep running."],
            ] as const).map(([mode, title, body]) => (
              <label key={mode} className="flex items-start gap-2 text-sm">
                <input type="radio" name="pf-sandbox-tls" className="mt-1" checked={value.tlsMode === mode} onChange={() => set({ tlsMode: mode })}
                  disabled={!canManage || (mode === "secret" && !certificate && value.tlsMode !== "secret")} />
                <span><span className="font-medium">{title}:</span> {body}</span>
              </label>
            ))}
          </fieldset>
          {installationId
            ? <SandboxCertificate installationId={installationId} stored={certificate} canManage={canManage} />
            : <p className="text-xs text-muted-foreground">Save the settings first: a certificate of yours is stored for a saved installation and checked against its sandbox domain.</p>}
          <p className="text-sm text-muted-foreground" aria-label="Sandboxes and the job scheduler">
            Sandboxes need the job scheduler: it fences each sandbox machine, keeps watching its firewall and ends sandboxes that are gone, and the provider cannot be set live without it.
            Switching the scheduler on also starts charging usage. The Platform setup defaults add no price rule for sandbox minutes: add one to the price plan (or one at 0), the provider is refused live without it.
            {schedulerOff ? " The scheduler is off on this ProxCloud now." : ""}
          </p>
        </>
      ) : null}
      {value.placement === "shared" ? (
        <Alert role="note" aria-label="What a shared node group gives up">
          <AlertTitle>What a shared node group gives up</AlertTitle>
          <AlertDescription>
            <ul className="list-disc pl-5">{SHARED_GIVES_UP.map((line) => <li key={line}>{line}</li>)}</ul>
            <span className="mt-3 flex items-start gap-2">
              <Checkbox id="sbxAccept" className="mt-0.5" checked={value.accept} disabled={!canManage} aria-invalid={acceptProblem ? true : undefined}
                aria-describedby={acceptProblem ? "sbxAccept-error" : undefined} onCheckedChange={(v) => set({ accept: v === true })} />
              <Label htmlFor="sbxAccept" className="font-normal">I have read this, and sandboxes on this site may run on a shared node group.</Label>
            </span>
            {acceptProblem ? <p id="sbxAccept-error" className="mt-1 text-xs text-destructive">{acceptProblem.message}</p> : null}
          </AlertDescription>
        </Alert>
      ) : null}
      {on && importsOffered ? (
        <div className="space-y-2 border p-3" role="group" aria-label="Sandbox templates">
          <p className="font-medium text-sm">Sandbox templates</p>
          {value.placement === "separate" ? <p className="text-sm text-muted-foreground">Digest imports and RUN builds require shared placement. Existing separate platforms are not migrated.</p> : (
            <>
              <div className="flex items-start gap-2">
                <Checkbox id="sbxImports" checked={value.imports === true} disabled={!canManage || (!registryEnabled && !value.imports)} aria-describedby="sbxImports-hint" onCheckedChange={(v) => set({ imports: v === true })} />
                <Label htmlFor="sbxImports">Allow imports from the project registry</Label>
              </div>
              <p id="sbxImports-hint" className="text-sm text-muted-foreground">{!registryEnabled ? "Enable the container registry on this installation first. " : "Run Check and Apply before new imports can start. "}Turning imports off keeps existing templates and their image pulls.</p>
              <div className="flex items-start gap-2">
                <Checkbox id="sbxBuilds" checked={value.builds === true} disabled={!canManage || (!registryEnabled && !value.builds)} aria-describedby="sbxBuilds-hint" onCheckedChange={(v) => set({ builds: v === true })} />
                <Label htmlFor="sbxBuilds">Allow template builds with RUN steps</Label>
              </div>
              <p id="sbxBuilds-hint" className="text-sm text-muted-foreground">Customer commands can run as root inside gVisor on shared sandbox nodes. One build runs at a time per installation, with 1 vCPU, 2 GiB memory and 10 GiB disk. Run Check and Apply before building. Imports are optional. COPY and named snapshots stay off.</p>
            </>
          )}
        </div>
      ) : null}
      {on && functionsOffered && value.placement === "separate" ? (
        // This release offers functions with placement shared only (platformlife.separateFunctionsRefused): no tick here.
        <Alert role="note" aria-label="What functions add">
          <AlertTitle>Functions (optional)</AlertTitle>
          <AlertDescription>
            <p>{SEPARATE_FUNCTIONS_REFUSED}</p>
            {separateProblem ? <p className="mt-1 text-destructive">{separateProblem.message}</p> : null}
          </AlertDescription>
        </Alert>
      ) : null}
      {on && functionsOffered && value.placement === "shared" ? (
        <>
          {/* The text comes first and the tick after it, in the page and in the reading order: nothing of functions is saved unread. */}
          <Alert role="note" aria-label="What functions add">
            <AlertTitle>Functions (optional)</AlertTitle>
            <AlertDescription>
              <p>
                Serverless functions on the sandbox machines: a tenant deploys a container image and calls it at https://&lt;name&gt;-&lt;6 hex&gt;.{value.domain.trim() || "<domain>"}.
                Traffic starts it, it stops when idle, and it is billed per minute while an instance runs. The install builds the function side; tenants see nothing
                until you switch Functions on on the sandbox provider&apos;s page. What it adds to what a shared node group gives up:
              </p>
              <ul className="list-disc pl-5">{FUNCTIONS_GIVE_UP.map((line) => <li key={line}>{line}</li>)}</ul>
              <span className="mt-3 flex items-start gap-2">
                <Checkbox id="sbxFunctions" className="mt-0.5" checked={fn.enabled} disabled={!canManage} aria-describedby="sbxFunctions-hint" onCheckedChange={(v) => setFn({ enabled: v === true, ...(v !== true && fn.builds ? { builds: { ...fn.builds, enabled: false, acknowledgeSharedNode: false, buildpacks: false } } : {}) })} />
                <Label htmlFor="sbxFunctions" className="font-normal">Functions: I have read this, and tenants of this site may run functions on the sandbox machines.</Label>
              </span>
              <p id="sbxFunctions-hint" className="mt-1 text-xs text-muted-foreground">
                Taking the tick away again is refused while the sandbox provider&apos;s functions block is on or a function exists. Sandboxes can be switched off with
                the tick set (the provider disabled, as always): the run ends every running function first and keeps the records, and sandboxes built again with
                functions run them again.
              </p>
            </AlertDescription>
          </Alert>
          {fn.enabled ? (
            <div className="grid gap-4 sm:grid-cols-2">
              <Field id="sbxFnUrl" label="Portal URL (optional)" value={fn.portalURL} onChange={(e) => setFn({ portalURL: e.target.value })} disabled={!canManage} problems={problems} placeholder="this API's own address"
                hint="Where sandbox-proxy reaches this ProxCloud's API over HTTPS, to start a stopped function and to report traffic. Empty: the save fills in this API's own address (PROXCLOUD_SELF_API_BASE_URL). The save and the Check refuse a portal whose certificate the proxy cannot verify (a compose portal in TLS mode internal: give its portal-ca.crt as the CA). A portal on a private address is closed to function pods; one on a public address they reach as the internet does, and its two internal routes answer only to the proxy's token." />
              <div className="grid content-start gap-1.5">
                <Label htmlFor="sbxFnCa">Portal CA (PEM, optional)</Label>
                <Textarea id="sbxFnCa" className="min-h-16 font-mono text-xs" value={fn.portalCA} onChange={(e) => setFn({ portalCA: e.target.value })} disabled={!canManage} autoComplete="off"
                  placeholder="-----BEGIN CERTIFICATE-----" aria-invalid={caProblem ? true : undefined} aria-describedby={caProblem ? "sbxFnCa-hint sbxFnCa-error" : "sbxFnCa-hint"} />
                <p id="sbxFnCa-hint" className="text-xs text-muted-foreground">The certificate that signed the portal&apos;s, for the proxy to trust. Empty: the portal&apos;s certificate is publicly trusted.</p>
                {caProblem ? <p id="sbxFnCa-error" className="text-xs text-destructive">{caProblem.message}</p> : null}
              </div>
            </div>
          ) : null}
          {fn.enabled && publicEdge ? <PublicEdgeSettings {...publicEdge} value={fn.publicEdge} built={built?.functions?.publicEdge} onChange={(edge) => setFn({ publicEdge: edge })}
            problems={problems} canManage={canManage} installationId={installationId} /> : null}
          {fn.enabled ? <GitHubBuildSettings value={fn.builds} onChange={(builds) => setFn({ builds })} canManage={canManage}
            canEnable={registryEnabled && buildsOffered} buildpacksOffered={buildpacksOffered} ready={buildsReady} installationId={installationId} dirty={draftDirty} problems={problems} /> : null}
        </>
      ) : null}
    </>
  )
}

// The database engines: PostgreSQL is always there, MariaDB is a tick that asks for its operator and puts it on sale.
// What it needs of the site stands beside the tick, before the save. unpriced: the engines no price rule prices, as the
// API checked them; undefined when it did not.
function DatabaseEngines({ form, onChange, bom, installation, unpriced, restoreOnly, canManage }: {
  form: Form; onChange: (on: boolean) => void; bom?: BOM; installation?: Installation; unpriced?: string[]; restoreOnly: boolean; canManage: boolean
}) {
  const sells = bomSellsMariaDB(bom), dbaas = form.groups.dbaas
  // Read again after each run, which is what changes it.
  const id = installation?.status.providers?.database
  const provider = useQuery({
    queryKey: [...PLATFORM_KEY, "databases", id, installation?.lastRunId, installation?.status.phase], queryFn: () => readProvider(id!), enabled: !!id, retry: false,
  })
  const now = provider.isLoading ? "" : mariadbNow(installation?.status, provider.error ? undefined : provider.data, form.mariadb, restoreOnly)
  const free = unpriced?.includes("mariadb")
  const plans = <Link to="/system/price-plans" className="underline underline-offset-4">Price plans</Link>
  const own = mariadbOwnRoom(provider.data)
  const room = own ? Math.floor(own / 5) : mariadbCeiling(dbaas.diskGiB)
  const small = Number(dbaas.cores) < 4 || Number(dbaas.memoryGiB) < 8
  return (
    <>
      <H3>Database engines</H3>
      <div className="grid gap-3">
        <label className="flex items-center gap-2 text-sm"><input type="checkbox" checked disabled readOnly /> PostgreSQL, always there</label>
        <label className="flex items-start gap-2 text-sm">
          <input type="checkbox" className="mt-1" checked={form.mariadb} disabled={!canManage || (!sells && !form.mariadb)} aria-describedby="pf-mariadb-hint" onChange={(e) => onChange(e.target.checked)} />
          <span>Sell MariaDB</span>
        </label>
        <div id="pf-mariadb-hint" className="grid gap-1 text-xs text-muted-foreground">
          {now ? <p className="font-medium">{now}</p> : null}
          {free && (sells || form.mariadb) ? <p className="font-medium text-destructive">No price rule matches MariaDB databases, so they would be billed as zero. Add one under {plans} first, or one at 0 to give them away knowingly.</p> : null}
          {sells ? null : bom ? <p>Release {bom.release}, which this platform runs or installs, cannot sell MariaDB: that needs a release whose database chart is 0.7.0 or newer and whose platform chart is 0.1.8 or newer.</p>
            : <p>The contents of the release this platform runs or installs were not read, so whether it can sell MariaDB is not known.</p>}
          <p>
            With the tick customers can create MariaDB 11.8 databases once an apply is past its step &quot;Create the two providers&quot;, also when a later step fails. It installs an operator, which takes about 256 MiB of memory on
            each dbaas machine and stays once it is there. Without the tick nobody can create an empty one, unless a MariaDB line of your own on the databases provider&apos;s page sells it. The databases that exist and their backups go on.
            Customers restore a backup into a new database themselves, also without the tick, as long as the database it was taken from exists.
          </p>
        </div>
        {form.mariadb ? (
          <ul aria-label="What MariaDB needs" className="grid list-disc gap-1 pl-5 text-sm">
            {mariadbRoomTooLarge(own, dbaas.diskGiB) ? <li className="font-medium text-destructive">
              Backups may not run at all. The databases provider has its own figure for the room of their copies, mariadbStagingGi of {own} GiB, set by hand, and an apply leaves it.
              That is more than half of the {dbaas.diskGiB} GiB that the system disk of a dbaas machine has in these settings. Where no machine has that much free, every backup and restore waits, also of an empty
              database, and a backup fails after 12 hours. Set the figure to {Math.floor(Number(dbaas.diskGiB) / 2)} or less through the API, or to 0 before the apply, which then writes half of the disk. Send
              the whole database block back with this one key changed: a request with this key alone deletes the engines on offer and the backup store (the command is in docs/managed-dbaas.md, &quot;One key of the
              database block&quot;). Only after that give the figure to the databases that exist (&quot;A new figure for the databases that exist&quot; there).
            </li> : <li>
              Backups work up to about {room} GiB of data in one database here. They are copied to the system disk of a dbaas machine first,
              which has {dbaas.diskGiB || "?"} GiB in these settings. A database with more keeps running and has no backup.
              {own ? ` The databases provider has its own figure for that room, mariadbStagingGi of ${own} GiB, set by hand: an apply leaves it, whatever the disk is.` : ""}
              {installation?.status.bom ? " A larger disk replaces the dbaas machines one by one, and a database with one instance is away while its machine is replaced." : ""}
            </li>}
            {form.s3.enabled
              ? <li>Each backup is a full copy in the internal store, which has {form.s3.internalCapacityGiB || "?"} GiB and also takes the log archive of every PostgreSQL database. Plan 9 times the data of all MariaDB databases together, or 27 times if each takes three backups a day.</li>
              : <li>Without object storage (Managed S3 below) MariaDB databases have no backups.</li>}
            <li>
              A database with several instances goes on with another one, as a rule within about half a minute, when the one that takes the writes stops and all others are healthy.
              When it goes away while another instance has an error or is being repaired, mariadb-operator 26.10.2 can leave the database read-only until you act.
              The operator guide (docs/managed-dbaas.md, &quot;A primary that goes away while a replica is broken&quot;) has the command.
            </li>
            {free || restoreOnly ? null : unpriced ? <li>A price rule matches MariaDB databases ({plans}).</li>
              : <li>Whether a price rule matches MariaDB databases was not checked. Look under {plans}: usage that matches no rule is billed as zero.</li>}
            {small ? <li>dbaas machines with less than 4 cores and 8 GiB of memory are tight for a second engine.</li> : null}
          </ul>
        ) : null}
      </div>
    </>
  )
}

// Whether the API answered a failed request with a refusal. A lost connection and an error of the server or of a proxy before
// it leave open what was stored.
const answered = (e: unknown) => e instanceof ApiError && e.status >= 400 && e.status < 500

// The page mounts this form anew (by key) when the stored settings changed, so it always starts from what is stored.
// locked: a run that ended without being settled still holds the installation, and the API refuses a save until then.
// conflict: the last Save was refused because someone else had saved first; the page keeps that across the remount.
// live: what the seed answers now, for the count of a group whose autoscaling is switched off.
export function SettingsStep({ installation, live, serviceId, multiple, canManage, locked, conflict, onConflict, onDirty }: {
  installation?: Installation; live?: Installation["live"]; serviceId: string; multiple: boolean; canManage: boolean; locked: boolean
  conflict: boolean; onConflict: (conflict: boolean) => void; onDirty: (dirty: boolean) => void
}) {
  const qc = useQueryClient()
  // The write-only actions of the gateway and of the registry (token, certificate): each posts to its own endpoint, never
  // through the settings save, and refreshes the platform query so the stored certificate / token presence refreshes.
  const storeAcmeToken = async (token: string, use?: "registry"): Promise<void> => {
    if (!installation) return
    try {
      await apiFetch(`${base(installation.id)}/store-acme-token`, { method: "PUT", body: { provider: "cloudflare", token, ...(use ? { use } : {}) } })
    } catch (e) {
      // Shown here; rethrown so the field keeps what the operator typed.
      toast.error(errMsg(e))
      throw e
    }
    toast.success("Cloudflare token stored. The next apply writes the ACME solver.")
    await qc.invalidateQueries({ queryKey: PLATFORM_KEY })
  }
  const uploadCert = async (use: "s3-gateway" | "registry", certificate: string, privateKey: string): Promise<void> => {
    if (!installation) return
    try {
      await apiFetch(`${base(installation.id)}/certificates/${use}`, { method: "PUT", body: { certificate, privateKey } })
    } catch (e) {
      // Shown here; rethrown so the field keeps what the operator typed.
      toast.error(errMsg(e))
      throw e
    }
    toast.success(`${use === "registry" ? "Registry" : "Gateway"} certificate stored. The next apply serves it.`)
    await qc.invalidateQueries({ queryKey: PLATFORM_KEY })
  }
  const cluster = useClusterInfo(serviceId)
  const stored = installation ? specToForm(installation.name, installation.spec) : emptyForm
  const [form, setFormState] = useState<Form>(stored)
  // Never from the cache alone: whoever comes back from the price plans sees whether the rule is there now.
  const setup = useQuery({ ...setupStatusQuery(serviceId, false), staleTime: 0 })
  // The site domain: from the public URL of this site the API answers in the setup status (seedUrl), else this page's own origin.
  const siteDomain = siteDomainFromUrl(setup.data?.seedUrl) || (typeof window === "undefined" ? "" : siteDomainFromUrl(window.location.origin))
  // Absent: no run built the saved pair, so it can be switched off and changed here.
  const heldBy = installation?.objectStoreHeldBy
  const s3Problems = validateManagedS3(form.s3, siteDomain, !heldBy)
  const s3Dirty = JSON.stringify(form.s3) !== JSON.stringify(specToManagedS3Form(installation?.spec.objectStore))
  const [shown, setShown] = useState(false) // problems are shown after the first Save
  useEffect(() => onDirty(false), [onDirty]) // a form that just mounted shows what is stored
  const setForm = (f: Form) => {
    setFormState(f)
    onDirty(JSON.stringify(f) !== JSON.stringify(stored))
  }
  const set = (k: keyof Form) => (e: React.ChangeEvent<HTMLInputElement | HTMLTextAreaElement>) => setForm({ ...form, [k]: e.target.value })
  const installed = !!installation?.status.bom
  const fixed = installed || !canManage // an input the API would refuse to change
  // The container registry: its price is read only while the switch is on, so a site without one asks nothing more.
  const reg = form.registry, turnsOn = reg.enabled && !installation?.spec.registry?.enabled
  const registryId = installation?.status.providers?.registry
  const regPrice = useQuery({ queryKey: [...PLATFORM_KEY, "registry-price", registryId], queryFn: () => readRegistryPrice(apiFetch, registryId), enabled: reg.enabled, retry: false })
  const priceInfo = regPrice.error ? undefined : regPrice.data
  const newPrice = reg.enabled && priceInfo?.planId && !priceInfo.rules.length ? priceShown(reg, turnsOn, priceInfo).trim() : undefined
  // Nobody switches it on, or sets a price, without having seen what customers pay now.
  const needsPrice = reg.enabled && (turnsOn || reg.price !== undefined)
  // As the S3 form: checked while it was changed. An untouched one sends the stored block and never blocks a save.
  const regDirty = JSON.stringify(reg) !== JSON.stringify(stored.registry)
  const regProblems: Problem[] = []
  if (reg.enabled) {
    // Whether a stored certificate serves the name is the API's to say (a wildcard does).
    if (reg.tlsMode === "upload" && !installation?.certificates?.registry) {
      regProblems.push({ field: "registry-tls", message: "Registry certificate: none is stored. Save the name with the registry off, upload the certificate, then switch the registry on." })
    }
    if (reg.tlsMode === "acme-dns-cloudflare" && !installation?.registryAcme?.stored && !installation?.storeAcme?.stored) {
      regProblems.push({ field: "registry-tls", message: `Registry certificate: no Cloudflare token is stored. ${installation ? "Store one below first, or upload a certificate." : TOKEN_ORDER}` })
    }
    if (needsPrice && !priceInfo) regProblems.push({ field: "registry-price", message: "Registry price: the price plans were not read, so what customers pay is not known. Read them again, then save." })
    if (newPrice !== undefined && (newPrice === "" ? turnsOn : !priceOK(newPrice))) regProblems.push({ field: "registry-price", message: "Registry price: an amount per GB-month with at most four decimals. 0 gives the storage away." })
  }
  const all = [...validate(form), ...regProblems].filter((p) => regDirty || !p.field.startsWith("registry-"))
  const problems = shown ? all : []
  // The S3 form checks only while it was changed: an untouched form sends the stored block and never blocks a save.
  const s3Blocking = s3Dirty ? s3Problems : []
  const nodes = (cluster.data?.nodes ?? []).map((n) => n.node)
  const siteNodes = useSiteNodes(serviceId)
  // The release an install or apply runs with: the installed one for a platform that stays on it, else this ProxCloud's.
  const bomSha = installation?.status.bom?.sha256 ?? ""
  const bom = useQuery({ queryKey: ["platform-bom", bomSha], queryFn: () => apiFetch<BOM>(`/admin/platform/bom${bomSha ? `?sha256=${bomSha}` : ""}`), retry: false, staleTime: 300_000 })
  const three = bomBuildsThree(bom.data)
  const autoscale: AutoscaleSite = { offered: bomAutoscales(bom.data), installation, live }
  // The API stores an enabled pair whatever BOM the platform is on, and one saved too early stops every apply.
  const s3TooEarly = !installed || bomOffersStore(bom.data) ? undefined
    : bom.data ? `The platform runs release ${bom.data.release}, which has no object storage. Upgrade the platform in step 4 first, then enable the stores here and apply.`
      : "The contents of the installed release were not read, so whether it has object storage is not known."
  // Why there is no registry to switch on, by the contents of the two releases: the one the platform is on, and this one's.
  const lacksRegistry = !!bom.data && !bomOffersRegistry(bom.data)
  const newest = useQuery({ queryKey: ["platform-bom", ""], queryFn: () => apiFetch<BOM>("/admin/platform/bom"), enabled: lacksRegistry && !!bomSha, retry: false, staleTime: 300_000 })
  const noRegistry = bom.isLoading || (lacksRegistry && newest.isLoading) ? "Reading what the release has…" : !bom.data ? "The contents of the release this platform runs or installs were not read, so whether it has a container registry is not known."
    : !lacksRegistry ? undefined
      : newest.error ? `The platform runs release ${bom.data.release}, which has no container registry. Whether this ProxCloud's newest release has one was not read.`
      : bomOffersRegistry(newest.data) ? `The platform runs release ${bom.data.release}, which has no container registry. Upgrade it to release ${newest.data!.release} in step 4 first, then switch the registry on here and apply.`
        : `Release ${bom.data.release}, which this platform runs or installs, has no container registry, so there is nothing to switch on yet.`
  const [preset, setPreset] = useState<Preset>("custom")
  const [notes, setNotes] = useState<string[]>([])
  const pick = (p: Preset) => {
    const filled = applyPreset(p, form, { nodes: siteNodes, three })
    setPreset(p)
    setNotes(filled.notes)
    setForm(filled.form)
  }
  // A control plane a run built with three machines stays three; a 3 that was saved and never applied goes back.
  const wasThree = (installation?.status.clusters?.[0]?.controlPlaneReplicas ?? 1) > 1
  // One control plane machine on each of three nodes: chosen before the first apply reaches the cluster, and fixed after it.
  const spread = form.cpNodes.length > 0
  const placed = placementFixed(installation)
  const spreads = bomSpreadsControlPlane(bom.data)
  // A new installation's attach choice defaults by whether the site already has projects (undefined: not counted).
  const projectList = useAdminList("/admin/project", !installation)
  const projects = projectList.data?.data?.length
  const attach = form.attach || attachDefault(projects)
  const siteKey = ["platform-site-changes", serviceId]
  const spec = (prev?: Installation["spec"]) => {
    const next = formToSpec({ ...form, attach }, prev, siteDomain, !heldBy, bomServesPages(bom.data), installation?.status.databaseEngines ?? [])
    // The API compares names in the saved specs. The runner still uses pc-platform on each seed.
    if (multiple && !prev) next.clusters[0].name = form.name
    return next
  }

  const save = useMutation({
    mutationFn: () => installation
      ? apiFetch<Installation>(base(installation.id), { method: "PUT", body: { name: form.name, spec: spec(installation.spec), rev: installation.rev, ...(newPrice ? { registryPrice: registryPriceRule(priceInfo!.planId!, newPrice) } : {}) } })
      : apiFetch<Installation>("/admin/platform/installations", { method: "POST", body: { name: form.name, serviceId, layout: "shared", spec: spec() } }),
    onSuccess: (saved) => {
      toast.success("Settings saved")
      const { siteChanges, ...row } = saved
      qc.setQueryData(siteKey, siteChanges ?? null)
      // Apply sends the rev this page holds: take the saved one now, or a click before the list is read again is refused.
      qc.setQueryData<Installation[]>([...PLATFORM_KEY, "installations"], (all) => all?.map((i) => i.id === row.id ? row : i))
      void qc.invalidateQueries({ queryKey: ["es-live", serviceId, "peer-fence"] })
      onDirty(false)
      onConflict(false)
      return qc.invalidateQueries({ queryKey: PLATFORM_KEY })
    },
    // Refused because the page's copy is behind (a plan that is gone answers 404): read the installation and the prices
    // again, which shows the other save or the run. Without a clear answer the save may have been stored, so the same: the
    // toast outlives this form, which the page mounts anew when it was.
    onError: (e) => {
      if (errCode(e) === "location_conflict") return // the operator can correct the draft in place
      if (!answered(e)) toast.error("No clear answer to the save came back. The settings are read again: check what the page shows now.")
      else if (!isConflict(e) && !(e instanceof ApiError && e.status === 404)) return
      if (errCode(e) === "rev_conflict") onConflict(true)
      void qc.invalidateQueries({ queryKey: PLATFORM_KEY })
    },
  })
  const locationConflict = errCode(save.error) === "location_conflict"
  const refused = errProblems(save.error)
  const refusedS3 = serverS3Problems(refused)
  const refusedRegistry = serverRegistryProblems(refused)
  const messages = locationConflict ? refused.map((p) => p
    .replace(/^spec\.sandbox\.domain /, "Sandbox domain ")
    .replace(/^spec\.objectStore\.host /, "S3 host ")
    .replace(/^spec\.registry\.host /, "Registry host ")) : refused
  // What the last save changed on the provider, so that nobody has to (blocked networks, the tenant zone). Kept in
  // the query cache, not in state: the page mounts this step anew after every save.
  const site = useQuery<Installation["siteChanges"] | null>({ queryKey: siteKey, queryFn: () => null, enabled: false, staleTime: Infinity }).data

  return (
    <StepCard n={1} title="Settings" description="What gets built and where. Saving keeps a draft: nothing is created on Proxmox until you press Install.">
      {installed ? (
        <p className="text-sm text-muted-foreground">
          The name, the network, the seed's node and address, the API address and the control plane's node were fixed by the first
          successful install. To change them, remove the installation and install again.
        </p>
      ) : null}
      <datalist id="pf-nodes">{nodes.map((n) => <option key={n} value={n} />)}</datalist>
      {/* An ESXi host attached as a storage is read-only: no field here can use it. */}
      <datalist id="pf-stores">{(cluster.data?.storages ?? []).filter((s) => s.type !== "esxi").map((s) => <option key={s.storage} value={s.storage} />)}</datalist>
      <datalist id="pf-bridges">{[...new Set((cluster.data?.bridges ?? []).filter((b) => !b.management).map((b) => b.iface))].map((b) => <option key={b} value={b} />)}</datalist>

      <fieldset className="grid gap-2" aria-describedby="pf-preset-hint">
        <legend className="mb-1.5 text-sm font-semibold">Start from</legend>
        <div className="grid gap-2 sm:grid-cols-3">
          {PRESETS.map((p) => (
            <label key={p.id} className={cn("flex items-start gap-2 border p-3 text-sm", preset === p.id && "border-foreground")}>
              <input type="radio" name="pf-preset" className="mt-1" checked={preset === p.id} disabled={fixed || (placed && spread)} onChange={() => pick(p.id)} />
              <span><span className="font-medium">{p.title}</span><span className="block text-muted-foreground">{p.text}</span></span>
            </label>
          ))}
        </div>
        <p id="pf-preset-hint" className="text-xs text-muted-foreground">
          {installed
            ? "A preset is a start for a new installation. This platform is installed, and a preset would resize and replace its machines, so change the fields below one by one."
            : "A choice fills in the nodes, counts and sizes below and nothing else. Every field stays yours to change, and what is saved is the fields, not the choice."}
        </p>
        {notes.length ? <ul aria-label="What the preset changed" className="list-disc pl-5 text-sm">{notes.map((n) => <li key={n}>{n}</li>)}</ul> : null}
        {preset === "standard" && form.sandbox.placement === "separate" ? (
          <p className="text-sm">Functions need the shared placement. Choose <strong>Shared node group</strong> under Sandboxes to run them.</p>
        ) : null}
      </fieldset>

      <H3>Layout</H3>
      <div className="grid gap-4 sm:grid-cols-2">
        <Field id="name" label="Name" value={form.name} onChange={set("name")} disabled={fixed} problems={problems} placeholder="lab"
          hint={multiple && !installation ? "Use a new name. It prefixes the provider names." : "The two providers are named after it: “lab Kubernetes” and “lab Databases”."} />
        <fieldset className="grid content-start gap-1.5">
          <legend className="mb-1.5 text-sm font-medium">Layout</legend>
          <label className="flex items-center gap-2 text-sm"><input type="radio" name="pf-layout" checked readOnly /> Shared: one cluster runs Kubernetes control planes and databases</label>
          <label className="flex items-center gap-2 text-sm text-muted-foreground"><input type="radio" name="pf-layout" disabled /> Separate clusters (in a later release)</label>
        </fieldset>
      </div>

      <H3>Tenants</H3>
      <AttachChoice value={form.attach} projects={projects} disabled={!canManage} onChange={(attach) => setForm({ ...form, attach })} />

      <H3>Access</H3>
      <p className="text-sm text-muted-foreground">
        Optional, and it can be set, changed or cleared later. With both fields filled, the ArgoCD of the platform cluster (every tenant cluster and
        database) answers at https://&lt;address&gt; after the next apply, with a self-signed certificate. Its admin can change everything on that cluster.
        The seed's ArgoCD never gets an address.
      </p>
      <div className="grid gap-4 sm:grid-cols-2">
        <Field id="argoAddress" label="ArgoCD address (optional)" value={form.argoAddress} onChange={set("argoAddress")} disabled={!canManage} problems={problems} placeholder="10.90.0.150"
          hint="One free address of the load balancer range. Tenants' load balancers draw from the same range." />
        <Field id="argoSources" label="Operator networks" value={form.argoSources} onChange={set("argoSources")} disabled={!canManage} problems={problems} placeholder="192.0.2.0/24"
          hint="Only these networks are let in, separated by commas. Where tenant traffic leaves under a Proxmox node's address (SNAT), a network that contains that address lets every tenant VM reach the login page: the Check warns." />
      </div>

      <H3>Node groups</H3>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="text-sm text-muted-foreground">Three groups of worker machines. The machines of a group are spread over the nodes you choose. Counts, sizes and nodes can change later.</p>
      </div>
      {GROUPS.map((g) => {
        const gf = form.groups[g]
        const setGroup = (next: Partial<typeof gf>) => setForm({ ...form, groups: { ...form.groups, [g]: { ...gf, ...next } } })
        return (
          <div key={g} className="grid gap-3 border p-3" role="group" aria-label={`Group ${g}`}>
            <p className="text-sm"><span className="font-mono font-medium">{g}</span> <span className="text-muted-foreground">runs {GROUP_USE[g]}</span></p>
            <NodePicker id={`${g}-nodes`} group={g} nodes={nodes} value={gf.nodes} onChange={(v) => setGroup({ nodes: v })} problems={problems} disabled={!canManage} />
            <GroupMachines id={g} group={g} value={gf} onChange={setGroup} problems={problems} disabled={!canManage} site={autoscale} />
          </div>
        )
      })}

      <DatabaseEngines form={form} onChange={(on) => setForm(sellMariaDB(form, on, preset))} bom={bom.data} installation={installation}
        unpriced={(setup.error ? undefined : setup.data?.unpricedDatabaseEngines) ?? undefined} restoreOnly={!setup.error && !!setup.data?.restoreOnlyDatabaseEngines?.includes("mariadb")} canManage={canManage} />

      <H3>Platform network</H3>
      <p className="text-sm text-muted-foreground">
        A network of its own for the seed and the platform cluster. Tenants must not reach the seed, the API
        address or the node range; they do reach the load balancer range.
      </p>
      <fieldset className="grid content-start gap-1.5" aria-describedby={problems.some((p) => p.field === "networkMode") ? "networkMode-error" : undefined}>
        <legend className="mb-1.5 text-sm font-medium">Where the network comes from</legend>
        <label className="flex items-start gap-2 text-sm">
          <input type="radio" name="pf-network-mode" className="mt-1" checked={form.networkMode === "bridge"} disabled={fixed} onChange={() => setForm({ ...form, networkMode: "bridge", bridge: "" })} />
          <span>An existing bridge. It exists on every node used, and your router routes the network. A VLAN tag is optional: with one, no bridge or vnet of its own is needed for the VLAN.</span>
        </label>
        <label className="flex items-start gap-2 text-sm">
          <input type="radio" name="pf-network-mode" className="mt-1" checked={form.networkMode === "routed"} disabled={fixed} onChange={() => setForm({ ...form, networkMode: "routed", vlan: "", bridge: "" })} />
          <span>Routed by the node (one Proxmox node only). ProxCloud makes the network as an SDN vnet whose gateway the node holds, with SNAT. Tenant traffic to the platform then never leaves the node. Everything outside the node needs a route to this network through the node's address. Not verified on a lab.</span>
        </label>
        {problems.filter((p) => p.field === "networkMode").map((p) => <p key={p.message} id="networkMode-error" className="text-xs text-destructive">{p.message}</p>)}
      </fieldset>
      {/* The name means another thing in each mode (a bridge that exists, a vnet that must not), so a switch empties it:
          a bridge's name carried into "routed" would ask Proxmox for a vnet named like a live interface. */}
      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
        {form.networkMode === "routed" ? (
          <Field id="bridge" label="Vnet name" value={form.bridge} onChange={set("bridge")} disabled={fixed} problems={problems} placeholder="pcplat0"
            hint="A name Proxmox does not have yet: the install makes the vnet." />
        ) : (
          <>
            <Field id="bridge" label="Bridge" list="pf-bridges" value={form.bridge} onChange={set("bridge")} disabled={fixed} problems={problems} placeholder="vmbr1" />
            <Field id="vlan" label="VLAN tag (optional)" inputMode="numeric" value={form.vlan} onChange={set("vlan")} disabled={fixed} problems={problems} placeholder="140"
              hint="1 to 4094. Every machine's NIC on the bridge gets this tag." />
          </>
        )}
        <Field id="prefix" label="Network" value={form.prefix} onChange={set("prefix")} disabled={fixed} problems={problems} placeholder="10.90.0.0/24" />
        <Field id="gateway" label="Gateway" value={form.gateway} onChange={set("gateway")} disabled={fixed} problems={problems} placeholder="10.90.0.1" />
        <Field id="dns" label="DNS servers" value={form.dns} onChange={set("dns")} disabled={fixed} problems={problems} placeholder="10.90.0.1"
          hint="One to three, separated by commas. If isolation blocks these servers, set separate DNS servers for the sandbox machines." />
        <Field id="mtu" label="MTU (optional)" inputMode="numeric" value={form.mtu} onChange={set("mtu")} disabled={fixed} problems={problems} placeholder="1500" />
        <Field id="endpoint" label="API address" value={form.endpoint} onChange={set("endpoint")} disabled={fixed} problems={problems} placeholder="10.90.0.10"
          hint="A free address the platform cluster's API answers on." />
        <Field id="nodeRange" label="Node range" value={form.nodeRange} onChange={set("nodeRange")} disabled={!canManage} problems={problems} placeholder="10.90.0.20-10.90.0.60"
          hint="Addresses for the machines, with one spare per group and node for updates. An autoscaled group counts at its maximum." />
        <Field id="metallbRange" label="Load balancer range" value={form.metallbRange} onChange={set("metallbRange")} disabled={!canManage} problems={problems} placeholder="10.90.0.100-10.90.0.150"
          hint="Addresses tenants reach their Kubernetes APIs and databases on." />
        <Field id="pveApiUrl" label="Proxmox API URL" value={form.pveApiUrl} onChange={set("pveApiUrl")} disabled={!canManage} problems={problems} placeholder="https://10.90.0.2:8006"
          hint="As machines on this network reach it." />
      </div>

      <H3>Seed</H3>
      <p className="text-sm text-muted-foreground">One small VM that builds the platform cluster and keeps it up to date.</p>
      <div className="grid gap-4 sm:grid-cols-2">
        <Field id="seedNode" label="Seed node" list="pf-nodes" value={form.seedNode} onChange={set("seedNode")} disabled={fixed} problems={problems} placeholder="pve1" />
        <Field id="seedAddress" label="Seed address" value={form.seedAddress} onChange={set("seedAddress")} disabled={fixed} problems={problems} placeholder="10.90.0.5" />
        <Sizes id="seed" what="Seed" value={form.seed} onChange={(m) => setForm({ ...form, seed: m })} problems={problems} disabled={!canManage} />
        <Field id="apiSources" label="Seed API sources" value={form.apiSources} onChange={set("apiSources")} disabled={!canManage} problems={problems} placeholder="192.0.2.10/32"
          hint="Networks that may reach the seed's API: at least the address ProxCloud reaches it from." />
        <div className="grid content-start gap-1.5 sm:col-span-2">
          <Label htmlFor="sshKeys">SSH public keys (optional)</Label>
          <Textarea id="sshKeys" className="font-mono text-xs" rows={2} value={form.sshKeys} onChange={set("sshKeys")} disabled={!canManage}
            aria-invalid={problems.some((p) => p.field === "sshKeys") || undefined} aria-describedby={problems.some((p) => p.field === "sshKeys") ? "sshKeys-hint sshKeys-error" : "sshKeys-hint"} />
          <p id="sshKeys-hint" className="text-xs text-muted-foreground">
            For emergencies only, one per line. With a key, the seed also accepts SSH from the API sources. ProxCloud never uses SSH.
          </p>
          {problems.some((p) => p.field === "sshKeys") ? (
            <p id="sshKeys-error" className="text-xs text-destructive">{problems.filter((p) => p.field === "sshKeys").map((p) => p.message).join(" ")}</p>
          ) : null}
        </div>
      </div>

      <H3>Control plane</H3>
      <div className="grid gap-4 sm:grid-cols-2">
        <Field id="cpNode" label="Control plane node" list="pf-nodes" value={form.cpNode} onChange={set("cpNode")} disabled={fixed || (placed && spread)} problems={problems} placeholder="pve1"
          hint={spread ? "The first of the three nodes." : "Every control plane machine of the platform cluster runs on this node."} />
        <Sizes id="cp" what="Control plane" value={form.cp} onChange={(m) => setForm({ ...form, cp: m })} problems={problems} disabled={!canManage} />
        <div className="grid content-start gap-1.5 sm:col-span-2">
          <Label htmlFor="cpReplicas">Control plane machines</Label>
          <select id="cpReplicas" className="h-9 w-full max-w-72 border bg-background px-2 text-sm" value={spread ? "spread" : form.cpReplicas} disabled={!canManage || (placed && spread)} aria-describedby="cpReplicas-hint"
            onChange={(e) => setForm({ ...form, ...(e.target.value === "spread" ? { cpReplicas: "3", cpNodes: ["", ""] } : { cpReplicas: e.target.value, cpNodes: [] }) })}>
            <option value="1" disabled={wasThree}>1</option>
            <option value="3" disabled={!three && form.cpReplicas !== "3"}>3, on this one node</option>
            <option value="spread" disabled={!spread && (placed || !spreads)}>3, one on each of three nodes</option>
          </select>
          <p id="cpReplicas-hint" className="text-xs text-muted-foreground">
            This is the platform cluster's own control plane, not a tenant's. Three machines keep its API up when one of their VMs is lost or replaced during an update.
            {spread
              ? " Each runs on its own Proxmox node, made from that node's copy of the template on its own store, so the API is meant to survive the loss of one node; the recovery time is not measured. This needs an existing bridge that all three nodes have. Each of the three nodes needs memory for two machines: "
              : " On one node they share it and one store, so they do not survive the loss of that node or of its disk, and three etcd members write more to that store than one. The node needs memory for one machine more than the count: "}
            an update makes the new machine before it removes an old one, and a machine that does not fit is refused for good.
            {spread
              ? placed ? " An apply has begun to build the platform cluster, so the three nodes are fixed." : " The three nodes are fixed once an apply begins to build the platform cluster."
              : " From 1 to 3 on this node can be done later, with Apply; once an apply has built three, back to 1 cannot. Not verified on a lab."}
            {!spread && placed ? " Three nodes can be chosen only before the first apply builds the platform cluster." : ""}
            {bom.data && !three ? " This release builds one: three need a release whose cluster chart is 0.1.14 or newer." : ""}
            {bom.data && three && !spreads && !placed ? " One on each of three nodes needs a release whose cluster chart is 0.3.5 or newer and whose Proxmox provider is build pc.6 or newer." : ""}
            {wasThree ? " A run built this platform with three, so it stays at three." : ""}
          </p>
        </div>
        {form.cpNodes.map((n, i) => (
          <Field key={i} id={`cpNode${i + 2}`} label={i ? "Third control plane node" : "Second control plane node"} list="pf-nodes" value={n} disabled={!canManage || placed} problems={problems} placeholder={`pve${i + 2}`}
            onChange={(e) => setForm({ ...form, cpNodes: form.cpNodes.with(i, e.target.value) })} />
        ))}
      </div>

      {bomOffersSandboxes(bom.data) || form.sandbox.placement !== "" ? (
        <SandboxSettings value={form.sandbox} onChange={(sandbox) => setForm({ ...form, sandbox })} nodes={nodes} problems={problems} canManage={canManage}
          built={installation?.status.sandbox} schedulerOff={!!installation?.schedulerNote} functionsOffered={bomOffersFunctions(bom.data) || form.sandbox.functions.stored}
          importsOffered={!!bom.data?.images?.sandboxImport || form.sandbox.imports !== undefined || form.sandbox.builds !== undefined} registryEnabled={form.registry.enabled}
          buildsOffered={!!bom.data?.images?.functionFetch && chartAtLeast(bom.data.components.find((c) => c.feature === "sandbox")?.chart.version ?? "", [0, 3, 1])}
          buildpacksOffered={!!bom.data?.images?.buildpacksBuilder && !!bom.data.images.buildpacksRun}
          buildsReady={!!installation?.spec.sandbox?.functions?.builds?.enabled && installation.status.phase === "ready" && !!installation.lastRunId && installation.status.sandbox?.functions?.buildProbe?.runId === installation.lastRunId}
          draftDirty={JSON.stringify(form) !== JSON.stringify(stored)} installationId={installation?.id} certificate={installation?.certificates?.sandbox} autoscale={autoscale}
          publicEdge={bomOffersPublicEdge(bom.data) || stored.sandbox.functions.publicEdge ? { saved: installation?.spec.sandbox?.functions?.publicEdge, providerId: installation?.status.providers?.sandbox,
            certificate: installation?.certificates?.["functions-public"], lbRange: form.metallbRange } : undefined} />
      ) : null}

      <H3>Storage</H3>
      <div className="grid gap-4 sm:grid-cols-3">
        <Field id="boot" label="Boot store" list="pf-stores" value={form.boot} onChange={set("boot")} disabled={!canManage} problems={problems} placeholder="local-zfs"
          hint="Disks of every machine, and the volumes of the platform's own components." />
        <Field id="iso" label="ISO store" list="pf-stores" value={form.iso} onChange={set("iso")} disabled={!canManage} problems={problems} placeholder="local"
          hint="Local to each node. Start-up data of the machines goes here." />
        <Field id="import" label="Import store (optional)" list="pf-stores" value={form.import} onChange={set("import")} disabled={!canManage} problems={problems}
          hint="Where the two images are downloaded, not the boot store. Empty: the provider's import store." />
      </div>

      <H3>Managed S3</H3>
      <ManagedS3Settings value={form.s3} free={!heldBy} heldBy={heldBy} tooEarly={s3TooEarly} pagesOffered={bomServesPages(bom.data)} issuerOffered={bomOffersIssuer(bom.data, "services-gateway")} onChange={(s3) => setForm({ ...form, s3 })} site={siteDomain} problems={shown || s3Dirty ? [...s3Problems, ...refusedS3] : []} readOnly={!canManage}
        storedCert={installation?.certificates?.["s3-gateway"]} caSum={installation?.status.objectStore?.tlsCaSum} tokenStored={installation?.storeAcme?.stored}
        onToken={installation ? (token) => storeAcmeToken(token) : undefined}
        onCert={installation ? (certificate, key) => uploadCert("s3-gateway", certificate, key) : undefined}
        onDownloadCA={installation?.status.objectStore?.tlsCa ? () => downloadGatewayCA(installation.name, installation.status.objectStore!.tlsCa!) : undefined} />
      {s3Blocking.length && !shown ? (
        <Alert variant="destructive" role="alert">
          <AlertTitle>{s3Blocking.length === 1 ? "One managed S3 setting needs correcting" : `${s3Blocking.length} managed S3 settings need correcting`}</AlertTitle>
          <AlertDescription><ul className="list-disc pl-5">{s3Blocking.map((p) => <li key={p.field + p.message}>{p.message}</li>)}</ul></AlertDescription>
        </Alert>
      ) : null}
      <H3>Container registry</H3>
      <RegistrySettings value={reg} onChange={(registry) => setForm({ ...form, registry })} installation={installation} unavailable={noRegistry} issuerOffered={bomOffersIssuer(bom.data, "registry")} site={siteDomain} canManage={canManage}
        problems={[...problems, ...refusedRegistry]} price={{ info: priceInfo, loading: regPrice.isLoading || (!!regPrice.error && regPrice.isFetching), error: regPrice.error, onRetry: () => void regPrice.refetch() }}
        onToken={installation ? (token) => storeAcmeToken(token, "registry") : undefined} onCert={installation ? (certificate, key) => uploadCert("registry", certificate, key) : undefined} />
      {shown && all.length ? (
        <Alert variant="destructive" role="alert">
          <AlertTitle>{all.length === 1 ? "One setting needs correcting" : `${all.length} settings need correcting`}</AlertTitle>
          <AlertDescription><ul className="list-disc pl-5">{all.map((p) => <li key={p.field + p.message}>{p.message}</li>)}</ul></AlertDescription>
        </Alert>
      ) : null}
      {conflict ? (
        <Alert>
          <AlertTitle>Someone else changed these settings</AlertTitle>
          <AlertDescription>Your change was not saved. The settings were read again and show what is stored now: enter your change once more, then save.</AlertDescription>
        </Alert>
      ) : null}
      {save.error && errCode(save.error) !== "rev_conflict" ? (
        <Alert variant="destructive" role="alert">
          <AlertTitle>{answered(save.error) ? "The settings were not saved" : "It is not known whether the settings were saved"}</AlertTitle>
          <AlertDescription>
            <p>{locationConflict && refused.length ? "Another location uses these settings. Change the values below and save again." : errMsg(save.error)}</p>
            {errCode(save.error) === "public_edge_in_use" ? <p>{PUBLIC_EDGE_DRAIN}</p> : messages.length ? <ul className="list-disc pl-5">{messages.map((p) => <li key={p}>{p}</li>)}</ul> : null}
          </AlertDescription>
        </Alert>
      ) : null}
      {serviceId ? <PeerFences serviceId={serviceId} /> : null}
      {site ? (
        <Alert role="status">
          <AlertTitle>The save also changed the provider</AlertTitle>
          <AlertDescription>
            <ul className="list-disc pl-5">
              {site.blockedCidrs?.length ? <li>Added to its blocked networks, so that tenants cannot reach the seed, the API address and the node range: <span className="font-mono">{site.blockedCidrs.join(", ")}</span>. The next provider sync writes the firewall rules (step 3 has the button).</li> : null}
              {site.blockedCidrsRemoved?.length ? <li>Taken off its blocked networks, because the settings no longer need them (an earlier save had added them): <span className="font-mono">{site.blockedCidrsRemoved.join(", ")}</span>. If a provider sync already wrote firewall rules for them, the next sync rewrites the rules on a provider with a project; on one without, the Check row <span className="font-mono">isolation</span> names the rules to delete by hand.</li> : null}
              {site.zoneWithoutDhcp ? <li>The default tenant zone <span className="font-mono">{site.zoneWithoutDhcp}</span> does not exist in Proxmox yet and is now set to be created without DHCP, which tenant Kubernetes clusters need.</li> : null}
              {site.problem ? <li>{site.problem}</li> : null}
            </ul>
          </AlertDescription>
        </Alert>
      ) : null}
      <div className="flex flex-wrap items-center gap-3">
        <Button
          disabled={!canManage || save.isPending || !serviceId || locked || (needsPrice && regPrice.isFetching)}
          onClick={() => {
            setShown(true)
            if (!all.length && !s3Blocking.length) save.mutate()
          }}
        >
          {save.isPending ? "Saving…" : installation ? "Save settings" : "Save draft"}
        </Button>
        {locked ? <span className="text-sm text-muted-foreground">The run above ended without finishing. Press Retry or remove the installation first; settings can be saved after that.</span> : null}
      </div>
    </StepCard>
  )
}

// ── Step 2: Proxmox identities ────────────────────────────────────────────────

export function IdentitiesStep({ installation, tokenId, canManage }: { installation: Installation; tokenId?: string; canManage: boolean }) {
  const qc = useQueryClient()
  const { boot, iso } = installation.spec.storage
  const held = { capi: !!installation.credentials?.capi, csi: !!installation.credentials?.csi }
  const qs = new URLSearchParams({ installation: installation.id })
  if (tokenId) qs.set("tokenId", tokenId)
  // The command is made for this installation's stores and for the secrets already stored: both are part of the key.
  const script = useQuery({
    queryKey: ["platform-script", qs.toString(), boot, iso, installation.spec.storage.import, held.capi, held.csi],
    queryFn: () => fetchText(`/admin/setup/proxmox-script?${qs}`),
    placeholderData: keepPreviousData,
    retry: false,
  })
  // The secrets live in these inputs only until they are sent: no answer carries them and nothing reads them back.
  const [line, setLine] = useState("")
  const [capi, setCapi] = useState("")
  const [csi, setCsi] = useState("")
  const lineProblem = line.trim() ? enrollProblem(line, installation.id) : null
  const bad = (v: string) => v.trim() !== "" && !TOKEN_SECRET.test(v.trim())
  const save = useMutation({
    mutationFn: (body: Record<string, unknown>) => apiFetch(`${base(installation.id)}/credentials`, { method: "PUT", body }),
    onSuccess: () => {
      setLine("")
      setCapi("")
      setCsi("")
      toast.success("Token secrets stored")
      return qc.invalidateQueries({ queryKey: PLATFORM_KEY })
    },
  })
  const secret = (id: string, token: string, value: string, set: (v: string) => void) => (
    <div className="grid content-start gap-1.5">
      <Label htmlFor={id}>Secret of <span className="font-mono">{token}</span></Label>
      <Input id={id} type="password" className="font-mono" autoComplete="new-password" data-1p-ignore data-lpignore="true" spellCheck={false} value={value} onChange={(e) => set(e.target.value)} disabled={!canManage}
        placeholder="xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx" aria-invalid={bad(value) || undefined} aria-describedby={`${id}-state`} />
      <p id={`${id}-state`} className="text-xs text-muted-foreground">
        {bad(value) ? <span className="text-destructive">Not a Proxmox token secret: it looks like xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx.</span> : null}
      </p>
    </div>
  )
  return (
    <StepCard n={2} title="Proxmox identities" description="One command as root on one node: ProxCloud holds no root password for Proxmox and asks for none.">
      <p className="text-sm text-muted-foreground">
        Paste this into a root shell on one node. It adds two users with one token each (<code>{CAPI_TOKEN}</code> builds the machines,{" "}
        <code>{CSI_TOKEN}</code> manages their volumes), the pool <code>proxcloud-seed</code> and their permissions, and can be run again.
        It is made for the boot store <code>{boot}</code> and the ISO store <code>{iso}</code>: after changing either in step 1, run it again.
        It prints no secret. Its last line starts with <code>{ENROLL_PREFIX}</code> and carries the secrets of the tokens it made: paste that line below.
        When one of the two tokens exists already and is not this installation's, the command stops before it changes anything and prints
        the command that removes the token, for you to run once you know nothing else uses it. The script of Platform setup gives the
        permissions for GPUs of servers. This command gives those for GPUs of Kubernetes nodes: run it again after you made a mapping of such cards.
      </p>
      {script.isLoading ? <Skeleton className="h-40" /> : null}
      <ErrorNote title="The command could not be generated" error={script.error} />
      {script.data && !script.error ? <CopyBlock text={script.data} label="root command" /> : null}
      <ul aria-label="Stored token secrets" className="text-sm" data-unsaved={!!(line || capi || csi) || undefined}>
        {([[CAPI_TOKEN, held.capi], [CSI_TOKEN, held.csi]] as const).map(([token, stored]) => (
          <li key={token}><span className="font-mono">{token}</span>: {stored ? "stored. It is never shown again." : "not stored yet."}</li>
        ))}
      </ul>
      <div className="grid gap-1.5">
        <Label htmlFor="enroll-line">The PC-ENROLL line the command printed</Label>
        <Input id="enroll-line" type="password" className="font-mono" autoComplete="new-password" data-1p-ignore data-lpignore="true" spellCheck={false} value={line}
          onChange={(e) => setLine(e.target.value)} disabled={!canManage} placeholder={`${ENROLL_PREFIX}…`} aria-invalid={!!lineProblem || undefined} aria-describedby="enroll-line-state" />
        <p id="enroll-line-state" className="text-xs text-muted-foreground">
          {lineProblem ? <span className="text-destructive">{lineProblem}</span> : "The line is a password: it is sent once and not kept on this page."}
        </p>
      </div>
      <ErrorNote title="The secrets were not stored" error={save.error} />
      <div>
        <Button disabled={!canManage || save.isPending || !line.trim() || !!lineProblem} onClick={() => save.mutate({ enroll: line.replace(/\s+/g, "") })}>
          {save.isPending ? "Storing…" : "Store the secrets"}
        </Button>
      </div>
      <details className="text-sm">
        <summary className="cursor-pointer text-muted-foreground">Enter the two secrets by hand instead</summary>
        <div className="mt-3 grid gap-3">
          <p className="text-muted-foreground">For a token made another way (<code>pveum user token add</code> prints its secret once).</p>
          <div className="grid gap-4 sm:grid-cols-2">
            {secret("capi-secret", CAPI_TOKEN, capi, setCapi)}
            {secret("csi-secret", CSI_TOKEN, csi, setCsi)}
          </div>
          <div>
            <Button variant="outline" disabled={!canManage || save.isPending || (!capi.trim() && !csi.trim()) || bad(capi) || bad(csi)}
              onClick={() => save.mutate({
                ...(capi.trim() ? { capi: { tokenId: CAPI_TOKEN, secret: capi.trim() } } : {}),
                ...(csi.trim() ? { csi: { tokenId: CSI_TOKEN, secret: csi.trim() } } : {}),
              })}>
              Store these secrets
            </Button>
          </div>
        </div>
      </details>
    </StepCard>
  )
}

// ── Step 3: Check ─────────────────────────────────────────────────────────────

const PROBE_RESULT = { open: "opened", refused: "answered (refused)", none: "no answer" } as const

// "Test the tenant path": the one check that opens a connection, and the only one that writes to Proxmox (a throwaway
// network and VM, removed again). It runs when the button is pressed, never with Check, and only on an installed platform.
function TenantPathTest({ installation, canManage }: { installation: Installation; canManage: boolean }) {
  const qc = useQueryClient()
  const key = [...PLATFORM_KEY, "tenant-path-probe", installation.id]
  const c = installation.spec.clusters[0]
  const nodes = [...new Set([...controlPlaneHosts(c.controlPlane), ...c.nodeGroups.flatMap((g) => g.nodes)])].sort()
  const [node, setNode] = useState(c.controlPlane.node)
  const probe = useQuery({
    queryKey: key,
    queryFn: () => apiFetch<TenantProbe>(`${base(installation.id)}/tenant-path-probe`).catch((e) => { if (errCode(e) === "no_probe") return null; throw e }),
    refetchInterval: (q) => (q.state.data?.state === "running" ? 3000 : false),
    retry: false,
  })
  const start = useMutation({
    mutationFn: () => apiFetch<TenantProbe>(`${base(installation.id)}/tenant-path-probe`, { method: "POST", body: { node } }),
    onSuccess: (p) => qc.setQueryData(key, p),
  })
  const p = probe.data
  const running = p?.state === "running"
  return (
    <section aria-label="Test of the tenant path" className="grid gap-2 border p-3 text-sm">
      <h3 className="font-semibold">Test the tenant path</h3>
      <p className="text-muted-foreground">
        The checks above read the configuration. This test opens a connection: it makes a small network in the tenant zone and a small VM on the
        chosen node, connects from it to what listens in the load balancer range, and removes both again. It costs one VM clone and two SDN applies,
        takes a few minutes, and needs a tenant cluster or database to connect to and, published on the node, an Ubuntu or Debian image that Template
        updates imported for this provider. The VM is cloned as a tenant's server is, never from a template someone else put on the cluster.
      </p>
      <div className="flex flex-wrap items-end gap-3">
        <div className="grid gap-1.5">
          <Label htmlFor="probe-node">Node to test from</Label>
          <select id="probe-node" className="h-9 border bg-background px-2 font-mono text-sm" value={node} onChange={(e) => setNode(e.target.value)} disabled={!canManage || running || start.isPending}>
            {nodes.map((n) => <option key={n} value={n}>{n}</option>)}
          </select>
        </div>
        <Button variant="outline" disabled={!canManage || running || start.isPending} onClick={() => start.mutate()}>
          {running || start.isPending ? "Testing…" : "Test the tenant path"}
        </Button>
      </div>
      <ErrorNote title="The test did not start" error={start.error} />
      <ErrorNote title="The last test could not be read" error={probe.error} />
      {p ? (
        <div className="grid gap-1.5" role="status">
          <p>
            <span className="mr-2 font-mono text-xs text-muted-foreground">{p.state}</span>
            {running ? `Running on ${p.node}${p.image ? `, from the image ${p.image}` : ""}: ${p.step || "starting"}.` : p.message}
          </p>
          {!running && p.targets?.length ? (
            <ul aria-label="Connections of the last test" className="list-disc pl-5 text-muted-foreground">
              {p.targets.map((t) => (
                <li key={`${t.address}:${t.port}`}>
                  <span className="font-mono">{t.address}:{t.port}</span> {t.result ? PROBE_RESULT[t.result] : "not tried"}
                  {t.expect === "closed" ? " (the platform's own API address: tenants must not reach it)" : ""}
                </li>
              ))}
            </ul>
          ) : null}
          {p.left?.length ? (
            <Alert variant="destructive"><AlertTitle>The cleanup left something behind</AlertTitle><AlertDescription><ul className="list-disc pl-5">{p.left.map((l) => <li key={l}>{l}</li>)}</ul></AlertDescription></Alert>
          ) : null}
          {!running && p.notes?.length ? (
            <ul aria-label="What Proxmox may keep" className="list-disc pl-5 text-muted-foreground">{p.notes.map((n) => <li key={n}>{n}</li>)}</ul>
          ) : null}
        </div>
      ) : null}
    </section>
  )
}

// The node leg command (docs/managed-services.md, "The path from tenants to the platform"): a root command per node, made
// by the API for this installation, which refuses it where no node needs a leg. Made when asked for, since most sites
// need none.
function NodeLeg({ installation }: { installation: Installation }) {
  const [leg, setLeg] = useState("")
  const script = useMutation({
    mutationFn: () => fetchText(`/admin/setup/proxmox-script?${new URLSearchParams({ installation: installation.id, leg: leg.trim() })}`),
  })
  return (
    <section aria-label="Node leg command" className="grid gap-2 border p-3 text-sm">
      <h3 className="font-semibold">Node leg command</h3>
      <p className="text-muted-foreground">
        For a platform network on a VLAN behind your router: it gives a node an address of its own on the platform bridge, its leg, so that tenant
        clusters and databases reach the platform, and it keeps that leg over network reloads and reboots. Run it on every node that translates tenant
        traffic and can host a platform machine or a managed database, each with its own free address. For an EVPN zone: on every exit node.
        A node that has a connected address on the platform bridge already gets no leg. If a route lookup shows that tenant traffic leaves on that bridge directly, it needs one source NAT rule only (<code>docs/managed-services.md</code>, &quot;SNAT only&quot;).
      </p>
      <p className="text-muted-foreground">
        Did you add a leg by hand (<code>ip addr add</code>), or write the file <code>/etc/network/interfaces.d/pc-tenant-leg</code>? Run it too, with
        the address left empty: it keeps the address the node has. The next network change in Proxmox removes a leg added by hand.
      </p>
      <form className="flex flex-wrap items-end gap-3" onSubmit={(e) => { e.preventDefault(); script.mutate() }}>
        <div className="grid gap-1.5">
          <Label htmlFor="node-leg">Address of the node (optional)</Label>
          {/* A command made for another address must not stay on the page beside this one. */}
          <Input id="node-leg" data-unsaved={!!leg || undefined} className="font-mono" autoComplete="off" value={leg} onChange={(e) => { setLeg(e.target.value); script.reset() }}
            placeholder="empty: keep the leg it has" aria-describedby="node-leg-hint" />
        </div>
        <Button type="submit" variant="outline" disabled={script.isPending}>{script.isPending ? "Making…" : "Show the command"}</Button>
      </form>
      <p id="node-leg-hint" className="text-xs text-muted-foreground">
        A free address of <span className="font-mono">{installation.spec.network.prefix}</span>, outside the node range and the load balancer range.
        For a new leg, first add it (as a /32) to the allowed networks of the databases that tenants use: the platform then sees it as the source of all
        tenant traffic through this node, also from subnets with SNAT off. Every tenant of the site passes that filter; password and TLS separate them.
      </p>
      <ErrorNote title="There is no node leg command" error={script.error} />
      {script.data ? <CopyBlock text={script.data} label="node leg command" /> : null}
    </section>
  )
}

export function CheckStep({ installation, multiple, canManage, dirty }: { installation: Installation; multiple: boolean; canManage: boolean; dirty: boolean }) {
  const check = useMutation({
    mutationFn: () => apiFetch<{ ok: boolean; checks: Check[] }>(`${base(installation.id)}/preflight`, { method: "POST", body: {} }),
  })
  // The isolation rules are written by a provider sync; nothing else on this page starts one (Go live does, once).
  // This job syncs the whole site. serviceId asks for the result for this provider; the recheck is installation-specific.
  const scope = multiple ? `?serviceId=${encodeURIComponent(installation.serviceId)}` : ""
  const sync = useMutation({
    mutationFn: () => apiFetch(`/admin/job/external-service/sync${scope}`, { method: "POST" }),
    onSuccess: () => check.mutate(),
  })
  const failed = (check.data?.checks ?? []).filter((c) => c.status === "fail")
  const warned = (check.data?.checks ?? []).filter((c) => c.status === "warn").length
  // Block volumes never fail a check, and what turns them on is not on this page: say so for the warning too.
  const todo = (check.data?.checks ?? []).filter((c) => c.status === "fail" || (c.id === "block-volumes" && c.status === "warn"))
  return (
    <StepCard n={3} title="Check" description="Reads Proxmox with the stored tokens and changes nothing. Install runs the same checks first.">
      <div className="flex flex-wrap items-center gap-3">
        <Button variant="outline" disabled={!canManage || check.isPending || dirty} onClick={() => check.mutate()}>
          {check.isPending ? "Checking…" : check.data ? "Check again" : "Check"}
        </Button>
        {dirty ? <span className="text-sm text-muted-foreground">Save the settings first: the check reads what is saved.</span> : null}
      </div>
      <ErrorNote title="The check did not run" error={check.error} />
      {check.data ? (
        <p className="text-sm" role="status">
          {check.data.ok ? (warned ? `No check failed. ${warned} ${warned === 1 ? "warning does" : "warnings do"} not stop the install: read ${warned === 1 ? "it" : "them"} below.` : "Every check passed.") : `${failed.length} of ${check.data.checks.length} checks failed.`}
        </p>
      ) : null}
      <CheckRows checks={check.data?.checks} />
      {installation.spec.network.mode === "routed" || installation.spec.network.vlan ? null : <NodeLeg installation={installation} />}
      {installation.status.bom ? <TenantPathTest installation={installation} canManage={canManage} /> : null}
      {todo.length ? (
        <div className="grid gap-2">
          <h3 className="text-sm font-semibold">What to do</h3>
          <ul aria-label="What to do" className="grid gap-2 text-sm">
            {todo.map((c) => (
              <li key={c.id} className="grid gap-1.5">
                <span><span className="mr-2 font-mono text-xs text-muted-foreground">{c.id}</span>{checkAction(c.id)}</span>
                {c.id === "isolation" ? (
                  <span className="flex flex-wrap items-center gap-3">
                    <Link to={`/system/cloud-providers/${installation.serviceId}`} className="underline underline-offset-4">Open the provider's page</Link>
                    <Button variant="outline" size="sm" disabled={!canManage || sync.isPending || check.isPending} onClick={() => sync.mutate()}>
                      {sync.isPending ? "Syncing…" : multiple ? "Sync all providers, then check again here" : "Run a provider sync, then check again"}
                    </Button>
                  </span>
                ) : c.id === "block-volumes" ? (
                  <Link to={`/system/cloud-providers/${installation.serviceId}`} className="justify-self-start underline underline-offset-4">Open the Proxmox provider's page</Link>
                ) : null}
              </li>
            ))}
          </ul>
          <ErrorNote title="The provider sync did not run" error={sync.error} />
        </div>
      ) : null}
    </StepCard>
  )
}

// ── Step 4: Review and install ────────────────────────────────────────────────

const short = (digest?: string) => (digest ? digest.replace(/^sha256:/, "").slice(0, 12) : "–")

// The move of an installed platform to this ProxCloud's release, as the plan gives it: allowed with every change and
// what it does, refused with each reason, or started and not finished. Starting it asks for the typed confirmation.
// With `replaces` it is the move offered in place of an unfinished upgrade toward that release.
// Starts an apply of an upgrade: targetBom "" continues the one in progress; part "seed" is the first of the two
// actions of an upgrade that replaces machines.
export type UpgradeStart = (targetBom: string, confirm: string, seedBackupTaken: boolean, part?: "" | "seed") => void

function UpgradePlan({ installation, upgrade, replaces, canManage, dirty, pending, onUpgrade }: {
  installation: Installation; upgrade: Upgrade; replaces?: string; canManage: boolean; dirty: boolean; pending: boolean; onUpgrade: UpgradeStart
}) {
  const id = replaces ? "pf-upgrade-instead" : "pf-upgrade"
  // What is being confirmed: the part ("" = the whole apply, or the platform part) and its phrase. null: nothing.
  const [asking, setAsking] = useState<{ part: "" | "seed"; confirm: string } | null>(null)
  const [typed, setTyped] = useState("")
  const { from, to } = upgrade
  const parts = upgrade.parts ?? []
  const twoPart = parts.length > 0 // the move replaces the platform cluster's machines: two actions, not one button
  const offered = upgrade.allowed && !upgrade.inProgress
  // The one reason the operator can answer: no backup of the seed VM that ProxCloud can see.
  const SEED_BACKUP = "seed_backup_missing"
  const needsBackup = !upgrade.inProgress && [...upgrade.blocking, ...parts.flatMap((p) => p.blocking)].some((b) => b.startsWith(SEED_BACKUP)) && (offered || twoPart)
  const [backupTaken, setBackupTaken] = useState(false)
  // An upgrade in progress is continued without a target: the record names it.
  const start = (part: "" | "seed", confirm: string) => onUpgrade(upgrade.inProgress ? "" : to.sha256, confirm, needsBackup && backupTaken, part)
  const noWayBack = upgrade.changes.find((c) => c.name === "roll")?.impact
  const units = upgrade.changes.filter((c) => c.name.startsWith("roll/"))
  const deleteFirst = (unit: string) => !!upgrade.changes.find((c) => c.name === "roll-vm/" + unit.slice(5))?.to?.includes("deleted first")
  const changes = twoPart ? upgrade.changes.filter((c) => c.name !== "roll" && !c.name.startsWith("roll/")) : upgrade.changes
  const partRow = (p: UpgradePart, n: number) => {
    const seed = p.id === "seed"
    const reasons = p.blocking.filter((b) => !b.startsWith(SEED_BACKUP))
    const label = seed ? "Seed and node image" : "Platform cluster"
    return (
      <li key={p.id} className="grid gap-1.5 border p-2" data-part={p.id}>
        <p>
          <span className="font-semibold">{n}. {label}{p.done ? " (done)" : ""}.</span>{" "}
          {seed
            ? "Imports the release's node image on every node the platform cluster uses, replaces k3s on the seed when the release names another, and moves the seed's own components. It replaces no machine and touches no tenant cluster or database."
            : "Replaces every machine of the platform cluster with one of the new Kubernetes version: the control plane first, then one node group and node at a time, as the table below says. Everything else of the release moves in the same run."}
        </p>
        {reasons.length ? (
          <ul aria-label={`What ${label} waits for`} className="list-disc pl-5">{reasons.map((b) => <li key={b}>{b}</li>)}</ul>
        ) : null}
        {p.done ? null : (
          <div>
            <Button variant="outline" disabled={!canManage || pending || dirty || !p.allowed || (needsBackup && !backupTaken)}
              onClick={() => { if (p.confirm) { setTyped(""); setAsking({ part: seed ? "seed" : "", confirm: p.confirm }) } else start(seed ? "seed" : "", "") }}>
              {seed ? "Seed and node image" : p.confirm || !upgrade.inProgress ? "Replace the machines" : "Resume the replacement"}
            </Button>
          </div>
        )}
      </li>
    )
  }
  return (
    <section aria-labelledby={id} className="grid gap-2 border p-3 text-sm">
      <h3 id={id} className="font-semibold">
        {twoPart ? `Kubernetes upgrade to release ${to.release}` : upgrade.inProgress ? `The upgrade to release ${to.release} has not finished` : offered ? `Upgrade to release ${to.release}${replaces ? " instead" : ""}` : replaces ? `Release ${to.release} cannot take the place of the unfinished upgrade` : `The platform stays on release ${from.release}`}
      </h3>
      {twoPart ? (
        <>
          {noWayBack ? <p role="note" className="font-semibold">{noWayBack}</p> : null}
          <p>
            Release <span className="font-mono">{to.release}</span> names another Kubernetes version or node image than the platform cluster runs, so its machines are replaced.
            It takes two actions, in this order.{upgrade.inProgress ? ` The upgrade has started: the record names release ${from.release} until the second action has succeeded, and nothing goes back to it.` : ` Apply this release does not upgrade: it runs with the installed release ${from.release}.`}
          </p>
          <ol aria-label="The two actions of the Kubernetes upgrade" className="grid gap-2">{parts.map((p, i) => partRow(p, i + 1))}</ol>
          {units.length ? (
            <div className="overflow-x-auto">
              <table className="w-full text-left text-xs">
                <caption className="sr-only">The machines the upgrade replaces, in order, and what stops meanwhile</caption>
                <thead><tr className="border-b"><th scope="col" className="py-1 pr-3">Unit</th><th scope="col" className="pr-3">From</th><th scope="col" className="pr-3">To</th><th scope="col" className="pr-3">How</th><th scope="col">What stops meanwhile</th></tr></thead>
                <tbody>
                  {units.map((u, i) => (
                    <tr key={u.name} className="border-b align-top last:border-0">
                      <td className="py-1 pr-3 font-mono">{i + 1}. {u.name.slice(5)}</td>
                      <td className="pr-3 font-mono break-all">{u.from}</td>
                      <td className="pr-3 font-mono break-all">{u.to}</td>
                      <td className="pr-3">{deleteFirst(u.name) ? "old machine deleted first" : "one more machine first"}</td>
                      <td>{u.impact}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : null}
        </>
      ) : upgrade.inProgress ? (
        <p>
          A run toward release <span className="font-mono">{to.release}</span> started and has not succeeded yet. Apply this release continues to it. Nothing goes back
          to release <span className="font-mono">{from.release}</span>, which the record names until a run has succeeded.
        </p>
      ) : replaces ? (
        <>
          <p>
            This ProxCloud carries the platform release <span className="font-mono">{to.release}</span>{offered ? " and can move the platform to it in place of" : ". It does not move the platform to it in place of"} the
            unfinished upgrade to release <span className="font-mono">{replaces}</span>{offered ? ": use it when that upgrade cannot finish." : "."} Apply this release and Retry continue to release <span className="font-mono">{replaces}</span>.
          </p>
          {offered ? null : <ul aria-label="Why the upgrade is refused" className="list-disc pl-5">{upgrade.blocking.map((b) => <li key={b}>{b}</li>)}</ul>}
        </>
      ) : offered ? (
        <p>
          This ProxCloud carries the platform release <span className="font-mono">{to.release}</span> and can move the platform to it.
          Apply this release does not upgrade: it runs with the installed release <span className="font-mono">{from.release}</span>.
        </p>
      ) : (
        <>
          <p>
            This ProxCloud carries the platform release <span className="font-mono">{to.release}</span> and does not move this platform to it. Apply this release runs with the
            installed release <span className="font-mono">{from.release}</span>, whose contents are listed above: it repairs what is missing, applies changed sizes and counts, and renews the credentials.
          </p>
          <ul aria-label="Why the upgrade is refused" className="list-disc pl-5">{upgrade.blocking.map((b) => <li key={b}>{b}</li>)}</ul>
        </>
      )}
      {offered || twoPart || upgrade.inProgress ? <UpgradeEffects installation={installation} upgrade={upgrade} /> : null}
      {changes.length ? (
        <div className="overflow-x-auto">
          <table className="w-full text-left text-xs">
            <caption className="sr-only">What differs between release {from.release} and release {to.release}</caption>
            <thead><tr className="border-b"><th scope="col" className="py-1 pr-3">Entry</th><th scope="col" className="pr-3">From</th><th scope="col" className="pr-3">To</th><th scope="col" className="pr-3">Kind</th><th scope="col">What the run does</th></tr></thead>
            <tbody>
              {changes.map((ch) => (
                <tr key={(ch.cluster ?? "") + ch.name} className="border-b align-top last:border-0">
                  <td className="py-1 pr-3 font-mono">{ch.cluster ? `${ch.cluster === "seed" ? "seed" : "platform cluster"}: ` : ""}{ch.name}</td>
                  <td className="pr-3 font-mono break-all">{ch.from || "–"}</td>
                  <td className="pr-3 font-mono break-all">{ch.to || "–"}</td>
                  <td className="pr-3">{ch.class}{ch.stage ? ` (stage ${ch.stage}${ch.wave !== undefined ? `, wave ${ch.wave}` : ""})` : ""}</td>
                  <td>{ch.blocking ?? ch.impact}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
      {(offered || twoPart) && upgrade.seedBackup ? (
        <div className="grid gap-2">
          <p><span className="font-semibold">Seed backup{upgrade.seedBackup.status === "ok" ? "" : " (needed before this upgrade)"}:</span> {upgrade.seedBackup.message}</p>
          {needsBackup ? (
            <div className="flex items-start gap-2">
              <Checkbox id={id + "-backup"} checked={backupTaken} disabled={!canManage} onCheckedChange={(v) => setBackupTaken(v === true)} className="mt-0.5" />
              <Label htmlFor={id + "-backup"} className="leading-snug font-normal">I checked in Proxmox: seed VM {installation.status?.seed?.vmid} has a backup made after it was created and younger than 24 hours</Label>
            </div>
          ) : null}
        </div>
      ) : null}
      {offered && !twoPart ? (
        <div className="flex flex-wrap items-center gap-3">
          <Button variant="outline" disabled={!canManage || pending || dirty || (needsBackup && !backupTaken)} onClick={() => { setTyped(""); setAsking({ part: "", confirm: upgrade.confirm ?? "" }) }}>Upgrade to release {to.release}</Button>
          <Link to="/docs/platform-admin/managed-services" className={LINK}>What an upgrade does</Link>
        </div>
      ) : null}
      {twoPart ? <Link to="/docs/platform-admin/managed-services" className={LINK}>What a Kubernetes upgrade does, and what it cannot undo</Link> : null}
      <Dialog open={!!asking} onOpenChange={(o) => !o && setAsking(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Upgrade “{installation.name}” to release {to.release}</DialogTitle>
            <DialogDescription>
              {twoPart && asking?.part === "" && noWayBack ? noWayBack + " " : ""}
              The run applies the changes of the plan in the order of its stages and waits after each step until the platform's components and the tenants that
              were healthy before are healthy again. If it fails after its first stage, Retry continues to release {to.release}: the platform does not go back to release {from.release}.
              Take a backup of the seed VM and a dump of the portal database first; the guide's section “Credentials and the seed backup” has the commands.
            </DialogDescription>
          </DialogHeader>
          <div className="grid gap-1.5">
            <Label htmlFor={id + "-confirm"}>Type <span className="font-mono">{asking?.confirm}</span> to confirm</Label>
            <Input id={id + "-confirm"} className="font-mono" autoComplete="off" value={typed} onChange={(e) => setTyped(e.target.value)} />
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setAsking(null)}>Not now</Button>
            <Button disabled={!canManage || !asking || typed !== asking.confirm || pending} onClick={() => { const a = asking!; setAsking(null); start(a.part, typed) }}>{pending ? "Starting…" : "Upgrade"}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </section>
  )
}

export function ReviewStep({ installation, plan, storageReason, canManage, dirty, onInstall, onUpgrade, installing, error }: {
  installation: Installation; plan: UseQueryResult<Plan>; storageReason: string; canManage: boolean; dirty: boolean; onInstall: () => void; onUpgrade: UpgradeStart; installing: boolean; error: unknown
}) {
  // The contents an apply runs with (the plan's target): the installed release for a platform that stays on an earlier
  // one, else this ProxCloud's own.
  const target = plan.data?.target.sha256 ?? ""
  const bom = useQuery({ queryKey: ["platform-bom", target], queryFn: () => apiFetch<BOM>(`/admin/platform/bom${target ? `?sha256=${target}` : ""}`), enabled: !plan.isPending, retry: false, staleTime: 300_000 })
  const s = installation.spec
  const c = s.clusters[0]
  const sum = (k: "min" | "max") => c.nodeGroups.reduce((n, g) => n + ((g.autoscale?.enabled && g.autoscale[k]) || g.count), 0)
  const [workers, most] = [sum("min"), sum("max")]
  const controlPlanes = c.controlPlane.replicas ?? 1
  // Cores and memory per Proxmox node: the seed, the control plane machines, and each group's machines spread over
  // its nodes; and the same with the spare machines of a rolling update.
  const load = plannedMemory(specToForm(installation.name, s))
  const siteNodes = useSiteNodes(installation.serviceId)
  const blocking = [...(plan.data?.blocking ?? []).filter((b) => !b.startsWith(STORE_PRESERVED + ":")), ...(storageReason ? [storageReason] : [])]
  const installed = !!installation.status.bom
  // A new installation changes nothing: its rows are the components, which stand above, and the engines that go on sale (Plan.NeedSale).
  const from = plan.data?.installed
  const changes = (plan.data?.changes ?? []).filter((ch) => from || ch.impact)
  return (
    <StepCard n={4} title="Review and install" description="What this release installs and what it creates on Proxmox.">
      <ErrorNote title="The release contents could not be read" error={bom.error} />
      {bom.data ? (
        <div className="grid gap-2 text-sm">
          <p>
            Release <span className="font-mono">{bom.data.release}</span> with Kubernetes <span className="font-mono">{bom.data.kubernetes.version}</span>.
            Two images are imported: the seed image <span className="font-mono">{bom.data.seed.image.package}@{short(bom.data.seed.image.digest)}</span> and
            the node image <span className="font-mono">{bom.data.kubernetes.nodeImage.package}@{short(bom.data.kubernetes.nodeImage.digest)}</span>.
          </p>
          <details>
            <summary className="cursor-pointer underline underline-offset-4">The {bom.data.components.length} components of this release</summary>
            <div className="mt-2 overflow-x-auto">
              <table className="w-full text-left text-xs">
                <thead><tr className="border-b"><th scope="col" className="py-1 pr-3">Component</th><th scope="col" className="pr-3">Version</th><th scope="col" className="pr-3">Runs on</th><th scope="col" className="pr-3">Group</th><th scope="col">Digest</th></tr></thead>
                <tbody className="font-mono">
                  {bom.data.components.map((k) => (
                    <tr key={k.cluster + k.name} className="border-b last:border-0">
                      <td className="py-1 pr-3">{k.name}</td><td className="pr-3">{k.chart.version}</td>
                      <td className="pr-3">{k.cluster === "seed" ? "seed" : "platform cluster"}</td><td className="pr-3">{k.group || "system"}</td><td>{short(k.chart.digest)}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </details>
        </div>
      ) : null}
      <div className="grid gap-1 text-sm">
        <h3 className="font-semibold">What is created</h3>
        <ul className="list-disc pl-5">
          <li>1 seed VM on {s.seed.node}, in the pool <code>{s.seed.pool || "proxcloud-seed"}</code>;</li>
          <li>{controlPlanes === 1 ? "1 control plane machine" : `${controlPlanes} control plane machines on ${controlPlaneHosts(c.controlPlane).join(", ")}`} and {workers} worker machines{most > workers ? `, up to ${most} with autoscaling,` : ""} in the pool <code>proxcloud-system</code>;</li>
          <li>the providers “{installation.name} Kubernetes” and “{installation.name} Databases”, held back from new projects until you attach them.</li>
        </ul>
      </div>
      <div className="grid gap-1 text-sm">
        <h3 className="font-semibold">What it takes on each node</h3>
        <ul aria-label="Cores and memory per node" className="list-disc pl-5">
          {Object.entries(load).sort().map(([node, l]) => {
            const at = siteNodes.find((n) => n.node === node)
            const read = !!at && at.maxMiB > 0
            return (
              <li key={node}>
                <span className="font-mono">{node}</span>: {l.cores} cores and {gib(l.run)} of memory; {gib(l.need)} with the one more machine an update of the control plane makes, {gib(l.spare)} with one more of each group as well{l.max > l.need ? `, ${gib(l.max)} with every autoscaled group at its maximum` : ""}.{" "}
                {!read ? "The node's memory was not read." : installed ? `The node has ${gib(at.maxMiB)}, ${gib(at.freeMiB)} of it free now, with this platform's machines running.`
                  : `The node has ${gib(at.freeMiB)} free of ${gib(at.maxMiB)}.`}
                {read && !installed && l.need > at.freeMiB ? <span className="font-medium text-destructive"> That is not enough.</span>
                  : read && !installed && l.spare > at.freeMiB ? " That holds the install; a later change that replaces a group's machines needs the larger figure." : null}
                {read && !installed && l.need <= at.freeMiB && l.max > at.freeMiB ? " The minimum fits and the maximum does not: the check refuses that. Lower the maximum or make room." : null}
              </li>
            )
          })}
        </ul>
        <p className="text-muted-foreground">
          Free is what Proxmox reports as not in use now. The Check's row <span className="font-mono">capacity</span> decides: it counts the configured memory of every VM
          and container on the node, running or not, as the machines are counted when they are cloned. A rolling update makes one spare machine for the control plane and one for
          each group on each of its nodes before it removes the old ones. The row fails without room for the control plane's or for a new maximum of a group that
          autoscales, and warns without room for the groups' spare machines.
        </p>
      </div>
      {!installed ? (
        <p className="text-sm text-muted-foreground">
          After the first successful install these cannot change: the name, the network, the seed's node and address, and the API address.
        </p>
      ) : null}
      <ErrorNote title="The plan could not be read" error={plan.error} />
      {from || changes.length ? (
        <div className="grid gap-1 text-sm">
          <h3 className="font-semibold">{from ? `Changes from the installed release ${from.release}` : "Database engines on sale"}</h3>
          {changes.length ? (
            <ul className="list-disc pl-5">
              {changes.map((ch) => (
                <li key={(ch.cluster ?? "") + ch.name}>
                  <span className="font-mono">{ch.name}</span>: {ch.from || "new"} → {ch.to || "removed"}{ch.blocking ? ` (blocked: ${ch.blocking})` : ""}
                  {ch.impact ? <span className="block text-muted-foreground">{ch.impact}</span> : null}
                </li>
              ))}
            </ul>
          ) : <p className="text-muted-foreground">No component changes version.</p>}
        </div>
      ) : null}
      {plan.data?.upgrade ? (
        <UpgradePlan installation={installation} upgrade={plan.data.upgrade} canManage={canManage && !storageReason} dirty={dirty} pending={installing} onUpgrade={onUpgrade} />
      ) : null}
      {plan.data?.upgrade && plan.data.replacement ? (
        <UpgradePlan installation={installation} upgrade={plan.data.replacement} replaces={plan.data.upgrade.to.release} canManage={canManage && !storageReason} dirty={dirty} pending={installing} onUpgrade={onUpgrade} />
      ) : null}
      {blocking.length ? (
        <Alert variant="destructive">
          <AlertTitle>This release cannot be applied to what is installed</AlertTitle>
          <AlertDescription><ul className="list-disc pl-5">{blocking.map((b) => <li key={b}>{b}</li>)}</ul></AlertDescription>
        </Alert>
      ) : null}
      {errCode(error) === "bom_installed" ? ( // the upgrade finished after this page read the plan (another session's run)
        <Alert>
          <AlertTitle>The platform is already on this release</AlertTitle>
          <AlertDescription>There is nothing to upgrade, and no run was started.</AlertDescription>
        </Alert>
      ) : <ErrorNote title="The run did not start" error={error} />}
      <div className="flex flex-wrap items-center gap-3">
        <Button disabled={!canManage || installing || dirty || blocking.length > 0} aria-describedby={storageReason ? "stored-s3-blocked" : undefined} onClick={onInstall}>
          {installing ? "Starting…" : installed ? "Apply this release" : "Install"}
        </Button>
        {dirty ? <span className="text-sm text-muted-foreground">Save the settings first.</span> : null}
        <Link to="/docs/platform-admin/managed-services" className={LINK}>What each stage does</Link>
      </div>
    </StepCard>
  )
}
