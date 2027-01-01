// GitHub runner sites: what is missing before a provider can run them, the runner network, the draft of the site record,
// and the pools of all projects. Nothing here admits a site: only the operator's approvals file does.
import { useState } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { PageHeader } from "@/components/layout/PageHeader"
import { StatusBadge } from "@/components/status-badge"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Skeleton } from "@/components/ui/skeleton"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { apiFetch } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"
import { fmtDateTime } from "@/lib/format"
import { useAdminGet, useAdminList } from "@/lib/hooks"
import { integrationChanged } from "@/lib/integration-cache"
import { CopyBlock, ErrorNote, LINK } from "@/pages/setup/common"
import type { CloudProvider } from "./CloudProvidersPage"
import { ConfigDialog } from "./IntegrationsPage"

type Pool = {
  id: string; name: string; projectId: string; serviceId: string; state: string; minIdle: number; max: number
  assignedWaiting: number; counts?: Record<string, number> | null; bootFailures?: number; drainReason?: string
}
type Site = { evidence: "pass" | "trial"; trialUntil?: string }
type Unproven = { id: string; poolId: string; serviceId: string; node: string; vmid: number; name: string; since?: string }
type Fleet = { unproven?: Unproven[]; pools: Pool[]; nodesByService: Record<string, Record<string, number>>; live: number; sites: Record<string, Site> }
type App = { id: string; config?: { purpose?: string; slug?: string } }
type Problem = { check: string; message: string }
type Draft = { problems: Problem[]; siteFile?: unknown; commitment?: string }

const FLEET = "/admin/runners/fleet"
const MANAGE = ["admin:service:manage", "admin:cloud_resource:manage"]
const selectClass = "h-9 w-full min-w-0 border border-input bg-background px-2 text-sm focus-visible:outline-ring disabled:opacity-50"

const DRAINED: Record<string, string> = {
  github_public_group: "The runner group allows public repositories.",
  github_installation_lost: "The App installation is suspended or removed.",
  github_installation_disconnected: "The App installation is unavailable.",
  github_scale_set_removed: "The scale set was deleted at GitHub.",
  project_disabled: "The project is disabled.",
  billing_suspended: "The project's billing is suspended.",
}

// The cases that admission asks for, docs/github-runners.md "What each case asks". The last two are optional.
const CASES = [
  ["S0", "A VM is made, started and deleted on each store"],
  ["S1(a)", "Never more VMs than the maximum"],
  ["S1(b)", "The listener is killed around an acknowledgement"],
  ["S1(c)", "An idle runner is removed while a job waits"],
  ["S1(d)", "A VM is killed, or reaches its deadline"],
  ["S1(e)", "An event from a fork runs nothing"],
  ["S1(f)", "GitHub rate limit used in an idle hour"],
  ["S1(g)", "A runner that was idle for 24 hours takes a job"],
  ["S1(h)", "The states of a runner can be told apart"],
  ["S1(i)", "The group becomes public, the App is removed"],
  ["S1(j)", "Who can connect the organization"],
  ["S1(k)", "More long jobs than the maximum"],
  ["S1(l)", "20 minutes without the portal"],
  ["S2", "Start time with several VMs at once"],
  ["S3", "Bytes written to each store"],
  ["S4", "A job reaches nothing internal"],
  ["S4(project-static)", "Optional: S4 on a project network with fixed addresses"],
  ["S4(project-dhcp)", "Optional: S4 on a project network with DHCP"],
] as const

// The order in which an operator works. A check that is not listed belongs to the last group.
const STEPS = [
  { title: "Fix the provider", checks: ["tls", "sdn-guard", "provider", "nodes", "node"] },
  { title: "Prepare or correct the runner network", checks: ["pool", "network"] },
  { title: "Bring in the runner image", checks: ["image", "store"] },
  { title: "Correct the site settings", checks: ["deny", "limits", "organizations"] },
  { title: "Complete the cases", checks: ["case", "record"] },
]

const words = (s: string) => [...new Set(s.split(/[\s,]+/).filter(Boolean))]

export default function RunnersPage() {
  const qc = useQueryClient()
  const { data: me } = useAdminMe()
  const can = (p: string) => !!me && hasPermission(me.permissions ?? [], p)
  const fleet = useAdminGet<Fleet>(FLEET)
  const services = useAdminList<CloudProvider>("/admin/service")
  const canReadApps = can("admin:integration:read")
  const apps = useAdminList<App>("/admin/integrations/type/GitHubApp", canReadApps)
  const app = apps.data?.data?.find((a) => a.config?.purpose === "runners")
  const [registering, setRegistering] = useState(false)

  const providers = services.data?.data?.filter((s) => s.config?.provider === "proxmox" && s.status !== "DISABLED") ?? []
  const nameOf = (id: string) => services.data?.data?.find((s) => s.id === id)?.name ?? id
  const f = fleet.data
  const siteIds = f ? [...new Set([...providers.map((p) => p.id), ...Object.keys(f.sites), ...Object.keys(f.nodesByService)])] : []
  const appMissing = apps.isSuccess && !app
  const next = !f ? ""
    : appMissing ? "Register the GitHub App for runners."
    : !Object.keys(f.sites).length ? "No provider is admitted. Prepare its network, then check it and draft its record below."
    : !f.pools.length ? "A project manager can now connect a GitHub organization and reserve a pool under Platform > GitHub runners in the client console."
    : ""

  return (
    <>
      <PageHeader
        title="GitHub runners"
        eyebrow="System"
        description="Which providers may run GitHub jobs in VMs, what is missing on the others, and the pools of all projects."
        actions={<Button variant="outline" disabled={fleet.isFetching} onClick={() => void fleet.refetch()}>Refresh</Button>}
      />
      <div className="grid grid-cols-1 gap-6">
        {next ? <p role="status" className="border-l-2 border-primary pl-3 text-sm"><b>Next step:</b> {next}</p> : null}

        <Card>
          <CardHeader>
            <CardTitle className="text-base">GitHub App</CardTitle>
            <CardDescription>
              Runners have an App of their own, with the organization permission Self-hosted runners: write. It never reads an image:
              the runner image comes in under <Link to="/system/template-updates" className="underline">Template updates</Link>. Pools
              work only with runner groups that are closed to public repositories.
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-wrap items-center gap-3 text-sm">
            <span>{app ? <>Registered: <code>{app.config?.slug}</code></>
              : appMissing ? "Not registered."
              : canReadApps && apps.isPending ? "Reading…" : "Unknown: the registration could not be read, or you need admin:integration:read."}</span>
            {app ? <Link to="/system/integrations" className={LINK}>Change it under Integrations</Link>
              : appMissing && can("admin:integration:manage") ? <Button variant="outline" size="sm" onClick={() => setRegistering(true)}>Register the App</Button> : null}
          </CardContent>
        </Card>

        <ErrorNote title="Could not read the runner fleet" error={fleet.error} />
        {fleet.isPending ? <Skeleton className="h-40" /> : null}
        {f ? <Sites ids={siteIds} fleet={f} nameOf={nameOf} /> : null}
        {f ? <Pools pools={f.pools} nameOf={nameOf} /> : null}
        {f?.unproven?.length ? <UnprovenSlots slots={f.unproven} nameOf={nameOf} canRelease={MANAGE.every(can)} released={() => void fleet.refetch()} /> : null}

        {MANAGE.every(can) ? <SiteForm providers={providers} />
          : me ? <p className="text-sm text-muted-foreground">To prepare or check a site you need {MANAGE.join(" and ")}.</p> : null}
      </div>
      {registering ? (
        <ConfigDialog target={{ vendor: "GitHubApp", installed: null, purpose: "runners" }} onClose={() => setRegistering(false)}
          onSaved={() => { setRegistering(false); integrationChanged(qc, "GitHubApp") }} />
      ) : null}
    </>
  )
}

function admission(site?: Site) {
  if (!site) return <Badge variant="outline">Not admitted</Badge>
  if (site.evidence === "pass") return <Badge variant="secondary">Admitted</Badge>
  const over = Date.parse(site.trialUntil ?? "") <= Date.now()
  return <><Badge variant="outline">{over ? "Trial ended" : "On trial"}</Badge> <span className="text-muted-foreground">
    {over ? "since" : "until"} {fmtDateTime(site.trialUntil)}. {over ? "No new VM starts. " : ""}Draft the record again with the measured results.</span></>
}

function Sites({ ids, fleet, nameOf }: { ids: string[]; fleet: Fleet; nameOf: (id: string) => string }) {
  return (
    <section aria-labelledby="runner-sites">
      <h2 id="runner-sites" className="text-eyebrow mb-3">Providers</h2>
      <p className="mb-2 text-sm text-muted-foreground">Admission as of the last start of the API. {fleet.live} runner VMs exist now.</p>
      <Table aria-label="Runner providers">
        <TableHeader><TableRow><TableHead>Provider</TableHead><TableHead>Admission</TableHead><TableHead>VMs on each node</TableHead></TableRow></TableHeader>
        <TableBody>
          {ids.map((id) => (
            <TableRow key={id}>
              <TableCell className="font-medium">{nameOf(id)}</TableCell>
              <TableCell className="whitespace-normal">{admission(fleet.sites[id])}</TableCell>
              <TableCell>{Object.entries(fleet.nodesByService[id] ?? {}).map(([node, n]) => `${node}: ${n}`).join(", ") || "None"}</TableCell>
            </TableRow>
          ))}
          {ids.length === 0 ? <TableRow><TableCell colSpan={3}>No enabled Proxmox provider.</TableCell></TableRow> : null}
        </TableBody>
      </Table>
    </section>
  )
}

function Pools({ pools, nameOf }: { pools: Pool[]; nameOf: (id: string) => string }) {
  return (
    <section aria-labelledby="runner-pools">
      <h2 id="runner-pools" className="text-eyebrow mb-3">Pools</h2>
      <Table aria-label="Runner pools">
        <TableHeader><TableRow>
          <TableHead>Pool</TableHead><TableHead>Project</TableHead><TableHead>Provider</TableHead><TableHead>State</TableHead>
          <TableHead>VMs now</TableHead><TableHead>Idle target / maximum</TableHead><TableHead>Jobs waiting</TableHead><TableHead>Failed boots</TableHead>
        </TableRow></TableHeader>
        <TableBody>
          {pools.map((p) => (
            <TableRow key={p.id}>
              <TableCell className="font-medium">{p.name}</TableCell>
              <TableCell><Link className="underline" to={`/clients/projects/${encodeURIComponent(p.projectId)}`}>{p.projectId}</Link></TableCell>
              <TableCell>{nameOf(p.serviceId)}</TableCell>
              <TableCell className="whitespace-normal"><StatusBadge status={p.state} />
                {p.drainReason ? <p className="text-xs text-muted-foreground">{DRAINED[p.drainReason] ?? p.drainReason}</p> : null}</TableCell>
              <TableCell>{Object.entries(p.counts ?? {}).map(([state, n]) => `${n} ${state.toLowerCase()}`).join(", ") || "None"}</TableCell>
              <TableCell>{p.minIdle} / {p.max}</TableCell>
              <TableCell>{p.assignedWaiting}</TableCell>
              <TableCell className="whitespace-normal">{p.bootFailures ? `${p.bootFailures} in a row${p.bootFailures >= 3 ? ". New VMs are delayed." : ""}` : "None"}</TableCell>
            </TableRow>
          ))}
          {pools.length === 0 ? <TableRow><TableCell colSpan={8}>No project has a pool.</TableCell></TableRow> : null}
        </TableBody>
      </Table>
    </section>
  )
}

// The slots that the controller cannot settle alone, docs/github-runners.md "What cannot be proven stays held".
function UnprovenSlots({ slots, nameOf, canRelease, released }: { slots: Unproven[]; nameOf: (id: string) => string; canRelease: boolean; released: () => void }) {
  const release = useMutation({
    mutationFn: (id: string) => apiFetch(`/admin/runners/slots/${encodeURIComponent(id)}`, { method: "DELETE" }),
    onSettled: released,
  })
  return (
    <section aria-labelledby="runner-unproven" className="grid gap-3">
      <h2 id="runner-unproven" className="text-eyebrow">Held slots</h2>
      <p className="text-sm text-muted-foreground">
        The portal asked for these VMs and could not find out whether they were made, so each keeps its place in the pool. Look in Proxmox
        for a VM with the name: if there is one, delete it. Then release the slot.
      </p>
      <Table>
        <TableHeader><TableRow><TableHead>VM name</TableHead><TableHead>Provider</TableHead><TableHead>Node</TableHead><TableHead>VM number</TableHead><TableHead>Since</TableHead>
          {canRelease ? <TableHead><span className="sr-only">Actions</span></TableHead> : null}</TableRow></TableHeader>
        <TableBody>
          {slots.map((s) => (
            <TableRow key={s.id}>
              <TableCell className="font-mono">{s.name}</TableCell>
              <TableCell>{nameOf(s.serviceId)}</TableCell>
              <TableCell>{s.node}</TableCell>
              <TableCell>{s.vmid}</TableCell>
              <TableCell>{fmtDateTime(s.since)}</TableCell>
              {canRelease ? <TableCell><Button variant="outline" size="sm" aria-label={`Release ${s.name}`} disabled={release.isPending} onClick={() => {
                if (window.confirm(`Release the slot of ${s.name}? Do it only if ${s.node} has no VM with this name and runs no clone of the runner template. Otherwise a VM stays behind that nobody counts. Nothing is changed in Proxmox.`)) release.mutate(s.id)
              }}>Release</Button></TableCell> : null}
            </TableRow>
          ))}
        </TableBody>
      </Table>
      <ErrorNote title="The slot was not released" error={release.error} />
    </section>
  )
}

const EMPTY = { serviceId: "", nodes: "", cidr: "", gateway: "", resolver: "", deny: "", poolLimit: "4", siteLimit: "8", maxCreating: "1", organizations: "", reference: "" }
type Form = typeof EMPTY
type Case = { result: string; measured: string; until: string; reference: string }
const NO_CASE: Case = { result: "", measured: "", until: "", reference: "" }

// The longest time that admission accepts: 90 days for a measured case, 14 for one on trial.
function longest(c: Case) {
  const at = Date.parse(c.measured)
  return Number.isNaN(at) ? "" : new Date(at + (c.result === "trial" ? 14 : 90) * 864e5).toISOString().slice(0, 10)
}

function SiteForm({ providers }: { providers: CloudProvider[] }) {
  const [form, setForm] = useState<Form>(EMPTY)
  const [cases, setCases] = useState<Record<string, Case>>({})
  const network = () => ({ serviceId: form.serviceId, nodes: words(form.nodes), cidr: form.cidr.trim(), gateway: form.gateway.trim() })
  const prepare = useMutation({
    mutationFn: () => apiFetch<{ pool: string; zone: string; vnet: string }>("/admin/runners/prepare", { method: "POST", body: network() }),
  })
  const draft = useMutation({
    mutationFn: () => apiFetch<Draft>("/admin/runners/site-draft", { method: "POST", body: {
      ...network(), resolver: form.resolver.trim(), deny: words(form.deny), organizations: words(form.organizations),
      poolLimit: Number(form.poolLimit), siteLimit: Number(form.siteLimit), maxCreating: Number(form.maxCreating),
      cases: CASES.flatMap(([id]) => {
        const c = cases[id]
        return c?.result ? [{ id, result: c.result, reviewRef: (c.reference || form.reference).trim(), measuredAt: `${c.measured}T00:00:00Z`, validUntil: `${c.until}T00:00:00Z` }] : []
      }),
    } }),
  })
  // An answer is about the values that were sent, so it goes with the first change.
  const changed = () => { draft.reset(); prepare.reset() }
  const input = (key: keyof Form, label: string, hint?: string, props?: React.ComponentProps<typeof Input>) => (
    <div className="grid content-start gap-1.5">
      <Label htmlFor={`runner-${key}`}>{label}</Label>
      <Input id={`runner-${key}`} className="font-mono" autoComplete="off" aria-describedby={hint ? `runner-${key}-hint` : undefined} {...props}
        value={form[key]} onChange={(e) => { setForm({ ...form, [key]: e.target.value }); changed() }} />
      {hint ? <p id={`runner-${key}-hint`} className="text-xs text-muted-foreground">{hint}</p> : null}
    </div>
  )
  const setCase = (id: string, change: Partial<Case>) => {
    const c = { ...NO_CASE, ...cases[id], ...change }
    if (change.result) c.measured ||= new Date().toISOString().slice(0, 10)
    if (!("until" in change) && !("reference" in change)) c.until = longest(c)
    setCases({ ...cases, [id]: c })
    changed()
  }

  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">Prepare and check a site</CardTitle>
        <CardDescription>
          The check reads the site and lists everything that is missing, so you can run it at any time, also before you have results. It
          changes nothing. A complete answer is a proposal: only your approvals file admits a site.
        </CardDescription>
      </CardHeader>
      <CardContent>
        <form className="grid grid-cols-1 gap-6" onSubmit={(e) => { e.preventDefault(); draft.mutate() }}>
          <fieldset className="grid min-w-0 gap-4" disabled={prepare.isPending || draft.isPending}>
            <legend className="mb-3 text-sm font-medium">1. Runner network</legend>
            <div className="grid gap-4 sm:grid-cols-2">
              <div className="grid content-start gap-1.5">
                <Label htmlFor="runner-serviceId">Provider</Label>
                <select id="runner-serviceId" required className={selectClass} value={form.serviceId}
                  onChange={(e) => { setForm({ ...form, serviceId: e.target.value }); changed() }}>
                  <option value="">Choose…</option>
                  {providers.map((p) => <option key={p.id} value={p.id}>{p.name || p.id}</option>)}
                </select>
              </div>
              {input("nodes", "Nodes", "All nodes that will run runner VMs.", { required: true, placeholder: "pve1, pve2" })}
              {input("cidr", "Network", "A free private IPv4 network that nothing else uses, /16 to /30.", { required: true, placeholder: "10.35.2.0/24" })}
              {input("gateway", "Gateway", "A usable address in that network.", { required: true, placeholder: "10.35.2.1" })}
            </div>
            <Button type="button" variant="outline" className="justify-self-start" onClick={(e) => {
              if (e.currentTarget.form?.reportValidity() && window.confirm("Make the runner pool, zone and network in Proxmox? This reloads the network configuration of the whole cluster. It starts no VM and can be repeated.")) prepare.mutate()
            }}>{prepare.isPending ? "Preparing, this can take minutes…" : "Prepare the network"}</Button>
          </fieldset>
          <ErrorNote title="The network is not ready" error={prepare.error} />
          {prepare.data ? <p role="status" className="text-sm">Ready on every node: pool {prepare.data.pool}, zone {prepare.data.zone}, network {prepare.data.vnet}.</p> : null}

          <fieldset className="grid min-w-0 gap-4" disabled={prepare.isPending || draft.isPending}>
            <legend className="mb-3 text-sm font-medium">2. Site settings</legend>
            <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
              {input("resolver", "DNS server", "A public IPv4 resolver for the VMs.", { placeholder: "9.9.9.9" })}
              {input("deny", "Networks a job must not reach", "Your own public ranges, at least one. Private ranges and IPv6 are always closed.", { placeholder: "198.51.100.0/24" })}
              {input("organizations", "GitHub organizations", "The logins that may have pools here.", { placeholder: "example-org" })}
              {input("poolLimit", "Most VMs in one pool", undefined, { type: "number", min: 1, max: 1000 })}
              {input("siteLimit", "Most VMs on the site", undefined, { type: "number", min: 1, max: 1000 })}
              {input("maxCreating", "VMs that start at once on a node", undefined, { type: "number", min: 1, max: 2 })}
            </div>
          </fieldset>

          <fieldset className="grid min-w-0 gap-4" disabled={prepare.isPending || draft.isPending}>
            <legend className="mb-3 text-sm font-medium">3. Results of the cases</legend>
            <p className="text-sm text-muted-foreground">
              Measured is valid for at most 90 days. On trial is for a case that you have not measured yet, for at most 14 days: run only your own
              test workflows meanwhile. The results count for every node above. Dates are UTC.
            </p>
            <div className="max-w-md">{input("reference", "Where the results are kept", "Used for every case without a reference of its own.", { placeholder: "qualification/2027-01" })}</div>
            <Table>
              <TableHeader><TableRow><TableHead>Case</TableHead><TableHead>Result</TableHead><TableHead>Measured on</TableHead><TableHead>Valid until</TableHead><TableHead>Own reference</TableHead></TableRow></TableHeader>
              <TableBody>
                {CASES.map(([id, title]) => {
                  const c = cases[id] ?? NO_CASE
                  return (
                    <TableRow key={id}>
                      <TableCell className="min-w-52 whitespace-normal"><span className="font-mono text-xs">{id}</span><br />{title}</TableCell>
                      <TableCell><select className={`${selectClass} min-w-28`} aria-label={`Result of ${id}`} value={c.result} onChange={(e) => setCase(id, { result: e.target.value })}>
                        <option value="">Missing</option><option value="pass">Measured</option><option value="trial">On trial</option>
                      </select></TableCell>
                      <TableCell><Input type="date" aria-label={`${id} measured on`} required={!!c.result} disabled={!c.result} value={c.measured} onChange={(e) => setCase(id, { measured: e.target.value })} /></TableCell>
                      <TableCell><Input type="date" aria-label={`${id} valid until`} required={!!c.result} disabled={!c.result} max={longest(c) || undefined} value={c.until} onChange={(e) => setCase(id, { until: e.target.value })} /></TableCell>
                      <TableCell><Input className="min-w-40 font-mono" aria-label={`Reference of ${id}`} disabled={!c.result} value={c.reference} onChange={(e) => setCase(id, { reference: e.target.value })} /></TableCell>
                    </TableRow>
                  )
                })}
              </TableBody>
            </Table>
            <Button type="submit" className="justify-self-start">{draft.isPending ? "Checking…" : "Check and draft the record"}</Button>
          </fieldset>
        </form>
        <div className="mt-6 grid grid-cols-1 gap-4 empty:hidden">
          <ErrorNote title="The site could not be checked" error={draft.error} />
          {draft.data ? <DraftResult draft={draft.data} serviceId={form.serviceId} /> : null}
        </div>
      </CardContent>
    </Card>
  )
}

function DraftResult({ draft, serviceId }: { draft: Draft; serviceId: string }) {
  if (draft.commitment && draft.siteFile) {
    return (
      <section aria-label="Site record" className="grid grid-cols-1 gap-3 text-sm">
        <p role="status"><b>Every check passed.</b> The site is not admitted yet. To admit it:</p>
        <ol className="list-decimal space-y-1 pl-5">
          <li>Let someone other than the person who measured compare the record with the results.</li>
          <li>Save it as the site file (PROXCLOUD_GITHUB_RUNNER_SITE_FILE) of every API replica. For a second provider, append its record to Sites.</li>
          <li>Add the commitment to commitments in the approvals file (PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE).</li>
          <li>Set PROXCLOUD_GITHUB_RUNNER_CONTROLLER=true and restart the API. The provider then shows as admitted above.</li>
        </ol>
        <p>The record holds no credential, but it describes your site: keep it private. A new check gives another commitment.</p>
        <h3 className="font-medium">Commitment</h3>
        <CopyBlock label="commitment" text={draft.commitment} />
        <h3 className="font-medium">Site file</h3>
        <CopyBlock label="site file" text={JSON.stringify(draft.siteFile, null, 2)} />
      </section>
    )
  }
  const groups = STEPS.map((s, i) => ({
    title: s.title,
    problems: draft.problems.filter((p) => s.checks.includes(p.check) || (i === STEPS.length - 1 && !STEPS.some((o) => o.checks.includes(p.check)))),
  })).filter((g) => g.problems.length)
  return (
    <section aria-label="What is missing" className="grid grid-cols-1 gap-4 text-sm">
      <p role="status"><b>Next step:</b> {groups[0]?.title ?? "Run the check again"}.</p>
      {groups.map((g) => (
        <div key={g.title}>
          <h3 className="font-medium">{g.title}</h3>
          <ul className="list-disc space-y-1 pl-5 break-words">{g.problems.map((p) => <li key={p.check + p.message}>{p.message}</li>)}</ul>
          {g.title === STEPS[0].title ? <Link className={LINK} to={`/system/cloud-providers/${encodeURIComponent(serviceId)}`}>Open the provider</Link> : null}
          {g.title === STEPS[2].title ? <Link className={LINK} to="/system/template-updates">Open Template updates</Link> : null}
        </div>
      ))}
    </section>
  )
}
