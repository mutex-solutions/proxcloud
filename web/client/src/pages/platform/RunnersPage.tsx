import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { PageHeader } from "@/components/layout/PageHeader"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { apiFetch, type CloudScope } from "@/lib/api"
import { sameService, useCloudList, useCloudScope, useProjectId } from "@/lib/hooks"
import { runnerAccess, runnerError, runnerProject, useRunnerAccess, type RunnerFlavor, type RunnerPlan, type RunnerPool } from "@/lib/runner-console"
import { RunnerPoolCard, RunnerSizing } from "./RunnerPoolCard"
import { isPrivateNetwork, networkName } from "@/pages/network/networkFields"

type Preview = {
  runsOn: string; quota: { servers: number; vcpus: number; ramMb: number; diskGb: number }
  jobDeadlineMinutes: number; admissionConfigured: boolean
}

export default function RunnersPage() {
  const pid = useProjectId()
  const scope = useCloudScope(pid)
  const status = useRunnerAccess(pid)
  const access = status.isSuccess ? runnerAccess(status.data) : undefined
  return <>
    <PageHeader eyebrow="Platform" title="GitHub runners" description="Plan a pool of one-job VMs for a private GitHub organization runner group." />
    <p className="mb-4 text-sm text-muted-foreground">Project: <code>{pid}</code> · Requires permission to manage this project's cloud resources. <a className="underline" href="/docs/guides/github-runners">Runner pool guide</a></p>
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
  const pools = useQuery({ queryKey: key, queryFn: () => apiFetch<RunnerPool[]>(base), retry: false,
    refetchInterval: q => q.state.status === 'success' && q.state.data?.length ? 5000 : false })
  const refresh = async () => {
    await Promise.all([qc.invalidateQueries({ queryKey: key }), qc.invalidateQueries({ queryKey: ["project-quota", pid] })])
  }
  const flavors = useQuery({
    queryKey: ["runner-flavors", pid, scope.serviceId, scope.region],
    queryFn: async () => {
      const rows = await apiFetch<{ result?: { data?: RunnerFlavor }[] }>(`${runnerProject(pid)}/cloud/action`, {
        method: "POST", cloud: scope, body: { type: "SERVER", action: "LIST_FLAVORS" },
      })
      return (rows.result ?? []).flatMap(({ data }) => data?.disk && !data.extra_specs?.["pci_passthrough:alias"] ? [data] : [])
    },
  })
  const networks = (useCloudList(pid, "NETWORK", "", false, scope).data ?? []).filter((r) => r.externalId && isPrivateNetwork(r) && sameService(r, scope))
  const [plan, setPlan] = useState<RunnerPlan>({ name: "", organization, group: "Default", serviceId: scope.serviceId, flavorId: "", minIdle: 1, max: 4, longestMinutes: 360 })
  const network = networks.find((n) => n.externalId === plan.networkId)
  const preview = useMutation({ mutationFn: (body: RunnerPlan) => apiFetch<Preview>(`${base}/preview`, { method: "POST", body }) })
  const change = useMutation({
    mutationFn: (body: RunnerPlan) => apiFetch(base, { method: "POST", body }),
    onSettled: async () => {
      preview.reset()
      await refresh()
    },
  })
  const result = preview.variables === plan ? preview.data : undefined
  if (pools.isError) return <p role="alert">{runnerError(pools.error)} <Button variant="outline" size="sm" onClick={() => void pools.refetch()}>Refresh pools</Button></p>
  if (!pools.isSuccess) return <p role="status">Loading project pools…</p>
  const error = flavors.error ?? change.error ?? preview.error
  return <div className="grid gap-5">
    <form className="grid gap-4 rounded-lg border p-5" onSubmit={(event) => { event.preventDefault(); preview.mutate(plan) }}>
      <h2 className="font-semibold">Check capacity</h2>
      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
        <div className="grid gap-2"><Label htmlFor="runner-linked-org">Linked GitHub organization</Label><Input id="runner-linked-org" value={organization} readOnly /></div>
        {([ ["group", "Runner group"], ["name", "Pool name"] ] as const).map(([field, title]) =>
          <div key={field} className="grid gap-2"><Label htmlFor={field}>{title}</Label>
            <Input id={field} required value={plan[field]} onChange={(e) => setPlan({ ...plan, [field]: e.target.value })} />
          </div>)}
        <RunnerSizing id="runner" plan={plan} flavors={flavors.data} onChange={setPlan} />
        <div className="grid gap-2"><Label htmlFor="runner-network">Network</Label>
          <select id="runner-network" className="h-9 rounded-md border bg-background px-2 text-sm" value={plan.networkId ?? ""} onChange={(e) => setPlan({ ...plan, networkId: e.target.value || undefined })}>
            <option value="">Isolated runner network</option>
            {networks.map((n) => <option key={n.externalId} value={n.externalId}>Project network {networkName(n)}</option>)}
          </select>
        </div>
      </div>
      {network && <p role="note" className="text-sm text-destructive">Everybody who can start a workflow in these repositories, pull requests from forks included if your GitHub settings let them run, can then reach the servers of this project{network.data?.network?.dhcp && " and can use their addresses"}.</p>}
      <p className="text-sm text-muted-foreground">Preview checks project quota only. It neither connects to GitHub nor reserves capacity. An idle target of zero keeps no standby VM; a job may wait for a cold start. A positive target does not guarantee a spare.</p>
      <Button className="justify-self-start" disabled={!flavors.isSuccess || preview.isPending || change.isPending}>Preview quota</Button>
      {result && <div role="status" className="grid gap-2 text-sm">
        <p>{result.quota.servers} VM slots · {result.quota.vcpus} vCPUs · {result.quota.ramMb} MiB RAM · {result.quota.diskGb} GiB disk</p>
        <p>Proposed label: <code>{result.runsOn}</code>. Job cutoff: {result.jobDeadlineMinutes} minutes. Keep workflow timeouts within {plan.longestMinutes} minutes.</p>
        {result.admissionConfigured === true ? <>
          <p>Only allow trusted workflows. Jobs have root access in the guest. GitHub enforces private group access; policy changes may take five minutes to detect. Fork approval settings are not checked.</p>
          <Button type="button" className="justify-self-start" disabled={!flavors.isSuccess || preview.isPending || change.isPending} onClick={() => change.mutate(plan)}>Reserve paused pool</Button>
        </> : <p>Preview only. This site has not enabled runner provisioning.</p>}
      </div>}
    </form>
    {error && <p role="alert" className="text-sm text-destructive">{runnerError(error)}</p>}
    <div className="flex items-center justify-between"><h2 className="font-semibold">Pools in this location</h2><Button variant="outline" disabled={pools.isFetching} onClick={() => void pools.refetch()}>Refresh</Button></div>
    {pools.isSuccess && !pools.data.some((p) => p.serviceId === scope.serviceId) && <p>No pools here yet.</p>}
    {pools.data.filter(p => p.serviceId === scope.serviceId).map(p => <RunnerPoolCard key={p.id} pid={pid} pool={p} flavors={flavors.data} refresh={refresh} />)}
  </div>
}
