import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { PageHeader } from "@/components/layout/PageHeader"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { apiFetch, type CloudScope } from "@/lib/api"
import { useCloudScope, useProjectId } from "@/lib/hooks"
import { runnerAccess, runnerProject, useRunnerAccess } from "@/lib/runner-console"

type Plan = {
  name: string; organization: string; group: string; serviceId: string; flavorId: string
  minIdle: number; max: number; longestMinutes: number
}
type Pool = Plan & { id: string; state: string; runsOn: string; assignedWaiting: number }
type Preview = {
  runsOn: string; quota: { servers: number; vcpus: number; ramMb: number; diskGb: number }
  jobDeadlineMinutes: number; admissionConfigured: boolean
}
type Flavor = { id: string; name: string; disk: number; extra_specs?: Record<string, string> }

export default function RunnersPage() {
  const pid = useProjectId()
  const scope = useCloudScope(pid)
  const status = useRunnerAccess(pid)
  const access = status.isSuccess ? runnerAccess(status.data) : undefined
  return <>
    <PageHeader eyebrow="Platform" title="GitHub runners" description="Plan a pool of one-job VMs for a private GitHub organization runner group." />
    <p className="mb-4 text-sm text-muted-foreground">Project: <code>{pid}</code> · Requires permission to manage this project's cloud resources.</p>
    {access ? <>
      <RunnerConnection key={pid} pid={pid} linked={access.organization} />
      {access.organization ? scope ? <RunnerPools key={`${pid}/${scope.serviceId}/${scope.region}/${access.organization}`} pid={pid} scope={scope} organization={access.organization} /> : <p>Select a compute location to plan a pool.</p> : <p>Connect a GitHub organization to this project to manage its runner pools.</p>}
    </> : <p role="status">{status.isPending ? "Checking project access…" : "Runner management is not available for this project or sign-in."}</p>}
  </>
}

function RunnerConnection({ pid, linked }: { pid: string; linked: string }) {
  const base = `/project/${encodeURIComponent(pid)}/github`
  const [organization, setOrganization] = useState("")
  const connect = useMutation({ mutationFn: (installed: boolean) => apiFetch<{url: string}>(`${base}/connect`, { body: {purpose: "runners", organization, installed} }),
    onSuccess: ({url}) => { const target = new URL(url); if (target.origin === "https://github.com") window.location.assign(target.href) } })
  return <section className="mb-5 space-y-2" aria-label="GitHub runners connection">
    <h2 className="font-medium">Connect an organization for runners</h2>
    <p>{linked ? `Connected: ${linked}. A new connection replaces it for this project only.` : "No organization connected."}</p>
    <p className="text-sm">Sign in as a GitHub organization administrator. Only use trusted workflows: jobs have guest root. Public repository groups are blocked; fork approval settings are not checked.</p>
    <Label htmlFor="connect-runner-org">Organization login</Label><Input id="connect-runner-org" value={organization} maxLength={39} onChange={e => setOrganization(e.target.value)} />
    <div className="flex gap-2"><Button variant="outline" disabled={!organization || connect.isPending} onClick={() => connect.mutate(false)}>Install runners App</Button>
      <Button variant="outline" disabled={!organization || connect.isPending} onClick={() => connect.mutate(true)}>Connect installed runners App</Button></div>
    {connect.isError && <p role="alert">Could not start the runner connection. Check the organization login and your project manage access.</p>}
  </section>
}

function RunnerPools({ pid, scope, organization }: { pid: string; scope: CloudScope; organization: string }) {
  const base = `${runnerProject(pid)}/runner-pools`
  const qc = useQueryClient()
  const key = ["runner-pools", pid]
  const pools = useQuery({ queryKey: key, queryFn: () => apiFetch<Pool[]>(base), retry: false })
  const flavors = useQuery({
    queryKey: ["runner-flavors", pid, scope.serviceId, scope.region],
    queryFn: async () => {
      const rows = await apiFetch<{ result?: { data?: Flavor }[] }>(`${runnerProject(pid)}/cloud/action`, {
        method: "POST", cloud: scope, body: { type: "SERVER", action: "LIST_FLAVORS" },
      })
      return (rows.result ?? []).flatMap(({ data }) => data?.disk && !data.extra_specs?.["pci_passthrough:alias"] ? [data] : [])
    },
  })
  const [plan, setPlan] = useState<Plan>({ name: "", organization, group: "Default", serviceId: scope.serviceId, flavorId: "", minIdle: 1, max: 4, longestMinutes: 360 })
  const preview = useMutation({ mutationFn: (body: Plan) => apiFetch<Preview>(`${base}/preview`, { method: "POST", body }) })
  const change = useMutation({
    mutationFn: ({ path, body, remove }: { path: string; body?: Plan; remove?: boolean }) =>
      apiFetch<Pool>(base + path, { method: remove ? "DELETE" : "POST", body }),
    onSuccess: () => {
      preview.reset()
      void qc.invalidateQueries({ queryKey: key })
      void qc.invalidateQueries({ queryKey: ["project-quota", pid] })
    },
  })
  const result = preview.variables === plan ? preview.data : undefined
  const error = pools.error ?? flavors.error ?? change.error ?? preview.error
  return <div className="grid gap-5">
    <form className="grid gap-4 rounded-lg border p-5" onSubmit={(event) => { event.preventDefault(); preview.mutate(plan) }}>
      <h2 className="font-semibold">Check capacity</h2>
      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
        <div className="grid gap-2"><Label htmlFor="runner-linked-org">Linked GitHub organization</Label><Input id="runner-linked-org" value={organization} readOnly /></div>
        {([ ["group", "Runner group"], ["name", "Pool name"] ] as const).map(([field, title]) =>
          <div key={field} className="grid gap-2"><Label htmlFor={field}>{title}</Label>
            <Input id={field} required value={plan[field]} onChange={(e) => setPlan({ ...plan, [field]: e.target.value })} />
          </div>)}
        <div className="grid gap-2"><Label htmlFor="runner-flavor">VM size</Label>
          <select id="runner-flavor" required className="h-9 rounded-md border bg-background px-2 text-sm" value={plan.flavorId} onChange={(e) => setPlan({ ...plan, flavorId: e.target.value })}>
            <option value="">Select size</option>
            {flavors.data?.map((f) => <option key={f.id} value={f.id}>{f.name || f.id}</option>)}
          </select>
        </div>
        {([ ["max", "Maximum VMs", 1, 1000], ["minIdle", "Idle target", 0, plan.max], ["longestMinutes", "Longest job (minutes)", 1, 7200] ] as const).map(([field, title, min, max]) =>
          <div key={field} className="grid gap-2"><Label htmlFor={field}>{title}</Label>
            <Input id={field} type="number" min={min} max={max} required value={plan[field]} onChange={(e) => setPlan({ ...plan, [field]: Number(e.target.value) })} />
          </div>)}
      </div>
      <p className="text-sm text-muted-foreground">Preview checks project quota only. It neither connects to GitHub nor reserves capacity. Set idle to zero for cold starts. At maximum capacity there may be no spare.</p>
      <Button className="justify-self-start" disabled={preview.isPending || change.isPending}>Preview quota</Button>
      {result && <div role="status" className="grid gap-2 text-sm">
        <p>{result.quota.servers} VM slots · {result.quota.vcpus} vCPUs · {result.quota.ramMb} MiB RAM · {result.quota.diskGb} GiB disk</p>
        <p>Proposed label: <code>{result.runsOn}</code>. Job cutoff: {result.jobDeadlineMinutes} minutes. Keep workflow timeouts within {plan.longestMinutes} minutes.</p>
        {result.admissionConfigured === true ? <>
          <p>Only allow trusted workflows. Jobs have root access in the guest. GitHub enforces private group access; policy changes may take five minutes to detect. Fork approval settings are not checked. Project networks are unavailable.</p>
          <Button type="button" className="justify-self-start" disabled={change.isPending} onClick={() => change.mutate({ path: "", body: plan })}>Reserve paused pool</Button>
        </> : <p>Preview only. This site has not enabled runner provisioning.</p>}
      </div>}
    </form>
    {error && <p role="alert" className="text-sm text-destructive">{error.message}</p>}
    <div className="flex items-center justify-between"><h2 className="font-semibold">Pools in this location</h2><Button variant="outline" disabled={pools.isFetching} onClick={() => void pools.refetch()}>Refresh</Button></div>
    {pools.isSuccess && !pools.data.some((p) => p.serviceId === scope.serviceId) && <p>No pools here yet.</p>}
    {pools.data?.filter((p) => p.serviceId === scope.serviceId).map((p) => <section className="grid gap-3 rounded-lg border p-5 text-sm" key={p.id}>
      <h3 className="font-semibold">{p.organization} / {p.name} · {p.state}</h3>
      <code>{p.runsOn}</code>
      <p>Idle target {p.minIdle} · Maximum {p.max} · Assigned and waiting: {p.assignedWaiting}. Jobs still queued at GitHub are not counted.</p>
      <div className="flex gap-2">
        <Button variant="outline" disabled={change.isPending || p.state === "DRAINING"} onClick={() => change.mutate({ path: `/${p.id}/${p.state === "PAUSED" ? "resume" : "drain"}` })}>{p.state === "PAUSED" ? "Resume" : "Drain"}</Button>
        {p.state === "PAUSED" && <Button variant="destructive" disabled={change.isPending} onClick={() => { if (window.confirm(`Delete ${p.name} and release its quota?`)) change.mutate({ path: `/${p.id}`, remove: true }) }}>Delete</Button>}
      </div>
    </section>)}
  </div>
}
