import { useState } from "react"
import { useMutation, useQuery } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api"
import { fmtBytes } from "@/lib/format"
import { changePool, poolActions, poolPath, resizePool, runnerError, runnerNetworkMode, type RunnerFlavor, type RunnerJob, type RunnerPlan, type RunnerPool, type RunnerSlot } from "@/lib/runner-console"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { StatusBadge } from "@/components/status-badge"
import type { CloudResource } from "@/lib/types"
import { networkName } from "@/pages/network/networkFields"

const stateNotes: Record<string, string> = {
  PAUSED: "No new VM reservations. The pool maximum still holds project quota.",
  ACTIVE: "The controller can admit assignments. Active does not mean a VM is online.",
  DRAINING: "New reservations are stopped. Existing slots are retained until removal is confirmed.",
  BLOCKED: "Admission is blocked. Check the organization connection and contact your operator if it persists.",
}

const drainNotes: Record<string, string> = {
  github_public_group: "The GitHub runner group allows public repositories. Make it private before resuming.",
  github_installation_lost: "GitHub reports that the runner App installation is suspended or removed.",
  github_installation_disconnected: "The runner App installation is unavailable. Idle VMs can be removed without GitHub confirmation; check GitHub for leftover registrations.",
  github_scale_set_removed: "The runner scale set of this pool was deleted at GitHub. Wait until the pool is paused, then resume it to create a new one.",
  project_disabled: "The project is disabled. Ask your operator to enable it before resuming.",
  billing_suspended: "Project billing is suspended. Restore billing before resuming.",
}

const capacityNotes: Record<string, string> = {
  max: "All VM slots of this pool are in use. A new job waits until a VM is removed.",
  node: "No more VMs can start now: no host has enough free CPU or memory for this size.",
  storage: "No more VMs can start now: the runner storage is full.",
  address: "The subnet has too few free addresses for this pool. Free an address or ask your operator for more space.",
  site: "No more VMs can start now: this location has reached its runner limit or takes no new runner work. Contact your operator if it persists.",
}

function JobRecord({ record: { vmId, job, provenMinutes } }: { record: RunnerJob }) {
  const result = job.lost ? "Lost" : job.completed ? job.result ? `Result: ${job.result}` : "Completed, result unknown" : "Not completed"
  return <li className="break-all"><code>{job.jobId || vmId}</code> · {result}
    {job.repository && <> · <a className="underline" target="_blank" rel="noopener noreferrer" href={`https://github.com/${job.repository.split("/").map(encodeURIComponent).join("/")}/actions/runs/${job.runId}`}>{job.repository} run {job.runId}</a></>}
    {" · "}Waited: {job.waitSeconds === undefined ? "unknown" : `${job.waitSeconds} s`}
    {" · "}VM disk I/O during the job: {job.io ? `${fmtBytes(job.io.readBytes)} read, ${fmtBytes(job.io.writtenBytes)} written` : "unknown"}
    {" · "}{job.completed && !job.lost && Number.isSafeInteger(provenMinutes) && provenMinutes > 0 ? `Verified execution: ${provenMinutes} min` : "Execution time unverified"}
  </li>
}

export function RunnerRecords({ pid, id }: { pid: string; id: string }) {
  const base = poolPath(pid, id)
  const slots = useQuery({ queryKey: ["runner-pools", pid, id, "vms"], queryFn: () => apiFetch<RunnerSlot[]>(`${base}/vms`), retry: false })
  const jobs = useQuery({ queryKey: ["runner-pools", pid, id, "jobs"], queryFn: () => apiFetch<RunnerJob[]>(`${base}/jobs`), retry: false })
  return <div className="grid gap-3 border-t pt-3">
    <div><h4 className="font-semibold">Live VM slots</h4>
      {slots.isError ? <p role="alert">{runnerError(slots.error)}</p> : slots.isPending ? <p>Loading slots…</p> : slots.data.length === 0 ? <p>No live slots recorded.</p> :
        <ul className="grid gap-1">{slots.data.map(v => <li key={v.id} className="break-all"><code>{v.id}</code> · {v.state} · reserved {v.reservedAt} · deadline {v.deadline}</li>)}</ul>}
    </div>
    <div><h4 className="font-semibold">Recent job records</h4>
      <p className="text-xs text-muted-foreground">Up to 50 records by VM reservation date. Verified execution time is not an invoice. Assignment alone does not establish usage. Disk I/O is what the VM read and wrote between the first and the last check of the job; a very short job has none.</p>
      {jobs.isError ? <p role="alert">{runnerError(jobs.error)}</p> : jobs.isPending ? <p>Loading jobs…</p> : jobs.data.length === 0 ? <p>No job records returned.</p> :
        <ul className="grid gap-1">{jobs.data.map(r => <JobRecord key={r.vmId} record={r} />)}</ul>}
    </div>
    <Button variant="outline" size="sm" className="justify-self-start" disabled={slots.isFetching || jobs.isFetching} onClick={() => { void slots.refetch(); void jobs.refetch() }}>Refresh records</Button>
  </div>
}

export function RunnerSizing({ id, plan, flavors, onChange }: { id: string; plan: RunnerPlan; flavors?: RunnerFlavor[]; onChange: (plan: RunnerPlan) => void }) {
  return <>
    <div className="grid gap-2"><Label htmlFor={`${id}-flavor`}>VM size</Label>
      <select id={`${id}-flavor`} required className="h-9 rounded-md border bg-background px-2 text-sm" value={plan.flavorId} onChange={(e) => onChange({ ...plan, flavorId: e.target.value })}>
        <option value="">Select size</option>
        {flavors?.map((f) => <option key={f.id} value={f.id}>{f.name || f.id}</option>)}
      </select>
    </div>
    {([ ["max", "Maximum VMs", 1, 1000], ["minIdle", "Idle target", 0, plan.max], ["longestMinutes", "Longest job (minutes)", 1, 1440] ] as const).map(([field, title, min, max]) =>
      <div key={field} className="grid gap-2"><Label htmlFor={`${id}-${field}`}>{title}</Label>
        <Input id={`${id}-${field}`} type="number" min={min} max={max} required value={plan[field]} onChange={(e) => onChange({ ...plan, [field]: Number(e.target.value) })} />
      </div>)}
    <p className="col-span-full text-sm text-muted-foreground">Longest job is at most 24 hours. GitHub does not know this limit, so set <code>timeout-minutes</code> in the workflow at or below it: the job then has 30 more minutes for its <code>always()</code> steps. A job that still runs after those 30 minutes is cut off, the run fails and its <code>always()</code> steps do not run. In rare cases a VM that waited for hours takes a job late and stops it earlier. That job is recorded as lost and is not billed.</p>
  </>
}

// networks are only those that the site offers to runners. Without one the pool can only be isolated and nothing is asked.
export function RunnerNetworkField({ value, networks, onChange }: { value?: string; networks: CloudResource[]; onChange: (networkId?: string) => void }) {
  const chosen = networks.find((n) => n.externalId === value)
  if (!value && networks.length === 0) return null
  return <>
    <div className="grid gap-2"><Label htmlFor="runner-network">Network</Label>
      <select id="runner-network" className="h-9 rounded-md border bg-background px-2 text-sm" value={value ?? ""} onChange={(e) => onChange(e.target.value || undefined)}>
        <option value="">Isolated runner network</option>
        {value && !chosen && <option value={value}>No longer offered: {value}</option>}
        {networks.map((n) => <option key={n.externalId} value={n.externalId}>Project network {networkName(n)}</option>)}
      </select>
    </div>
    {value && !chosen && <p role="alert" className="col-span-full text-sm text-destructive">This network is no longer offered for runners here. Choose another one.</p>}
    {chosen && <p role="note" className="col-span-full text-sm text-destructive">Everybody who can start a workflow in these repositories, pull requests from forks included if your GitHub settings let them run, can then reach the servers of this project{runnerNetworkMode(chosen) === "project-dhcp" && " and can use their addresses"}. Jobs have root access in their VM.</p>}
  </>
}

// Without a connected organization the server refuses to resume or resize a pool. Draining and deleting need none.
export function RunnerPoolCard({ pid, pool: p, linked = true, flavors, refresh }: { pid: string; pool: RunnerPool; linked?: boolean; flavors?: RunnerFlavor[]; refresh: () => Promise<void> }) {
  const [records, setRecords] = useState(false)
  const [size, setSize] = useState<RunnerPlan>()
  const change = useMutation({ mutationFn: (plan: RunnerPlan) => resizePool(pid, p, plan), onSuccess: () => setSize(undefined), onSettled: refresh })
  const action = useMutation({ mutationFn: (op: 'resume' | 'drain' | 'delete') => changePool(pid, p.id, op), onSettled: refresh })
  const { resume, resize, drain, remove } = poolActions(p)
  const note = p.operation === 'RESUME_PENDING' ? 'Resume pending. Wait for the controller to verify and activate the pool.'
    : p.operation === 'DELETE_PENDING' ? 'Delete pending. Quota is retained until cleanup is confirmed.' : p.operation
  return <section className="grid gap-2 rounded-lg border p-5 text-sm" aria-label={`Runner pool ${p.name}`}>
    <div className="flex flex-wrap items-center gap-2"><h3 className="font-semibold">{p.organization} / {p.name}</h3><StatusBadge status={p.state} /></div>
    {note && <p role="status">{note}</p>}
    {p.drainReason && <p role="status">{drainNotes[p.drainReason] ?? "The pool was drained automatically."}</p>}
    {!!p.bootFailures && <p role="status">{p.bootFailures >= 3 && "Degraded: new VM reservations are delayed. "}Consecutive boot timeouts: {p.bootFailures}.</p>}
    {p.capacityReason && <p role="status">{capacityNotes[p.capacityReason] ?? "No more VMs can start now."}</p>}
    <p>{stateNotes[p.state] ?? "Unknown pool state. Refresh before making changes."}</p>
    <p>Private group: {p.group} · Workflow label: <code>{p.runsOn}</code></p>
    <p>Size per VM: {p.size.vcpus} vCPUs · {p.size.ramMb} MiB RAM · {p.size.diskGb} GiB disk</p>
    <p>Idle target: {p.minIdle} · Maximum VM slots: {p.max} · Longest job: {p.longestMinutes} min</p>
    {p.networkId && <p>Project network: <code>{p.networkId}</code>. Jobs can reach the servers of this project{p.networkMode === "project-dhcp" && " and can use their addresses"}. The network cannot be deleted while this pool uses it.</p>}
    {p.vms && <p>VMs: {p.vms.starting} starting · {p.vms.idle} idle · {p.vms.busy} busy · {p.vms.removing} removing, of {p.max}</p>}
    <p>Assigned and waiting: {p.assignedWaiting}. This is not the total GitHub queue.</p>
    <p><a className="underline" href={`/p/${encodeURIComponent(pid)}/billing/history`}>Spend of this project</a>: job minutes and standby are separate lines on the bill.</p>
    <div className="flex flex-wrap gap-2">
      {linked && resume && <Button variant="outline" disabled={action.isPending} onClick={() => action.mutate('resume')}>Request resume</Button>}
      {linked && resize && <Button variant="outline" aria-expanded={!!size} disabled={change.isPending} onClick={() => { change.reset(); setSize(size ? undefined : p) }}>Resize pool</Button>}
      {drain && <Button variant="outline" disabled={action.isPending} onClick={() => action.mutate('drain')}>Drain pool</Button>}
      {remove && <Button variant="destructive" disabled={action.isPending} onClick={() => { if (window.confirm(`Delete ${p.name} from project ${pid}? Its quota is released only after cleanup.`)) action.mutate('delete') }}>Delete pool</Button>}
      <Button variant="outline" aria-expanded={records} onClick={() => setRecords(!records)}>{records ? 'Hide' : 'View'} slots and jobs</Button>
    </div>
    {linked && resize && size && <form className="grid gap-4 border-t pt-3 sm:grid-cols-2 lg:grid-cols-4" onSubmit={(event) => { event.preventDefault(); change.mutate(size) }}>
      <RunnerSizing id={`resize-${p.id}`} plan={size} flavors={flavors} onChange={setSize} />
      <p className="col-span-full text-muted-foreground">The new maximum replaces this pool&apos;s project quota at once. The workflow label stays the same, and the pool stays paused until you resume it.</p>
      <Button className="justify-self-start" disabled={!flavors || change.isPending || action.isPending}>Save size</Button>
    </form>}
    {change.isError && <p role="alert">{runnerError(change.error)}</p>}
    {action.isError && <p role="alert">{runnerError(action.error)}</p>}
    {action.isSuccess && !note && <p role="status">Request accepted. The pool state above is reported by the server.</p>}
    {records && <RunnerRecords pid={pid} id={p.id} />}
  </section>
}
