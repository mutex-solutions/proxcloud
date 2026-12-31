import { useState } from "react"
import { useMutation, useQuery } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api"
import { changePool, poolActions, poolPath, runnerError, type RunnerJob, type RunnerPool, type RunnerSlot } from "@/lib/runner-console"
import { Button } from "@/components/ui/button"
import { StatusBadge } from "@/components/status-badge"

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
  project_disabled: "The project is disabled. Ask your operator to enable it before resuming.",
  billing_suspended: "Project billing is suspended. Restore billing before resuming.",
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
      <p className="text-xs text-muted-foreground">Up to 50 records by VM reservation date. Verified execution time is not an invoice. Assignment alone does not establish usage.</p>
      {jobs.isError ? <p role="alert">{runnerError(jobs.error)}</p> : jobs.isPending ? <p>Loading jobs…</p> : jobs.data.length === 0 ? <p>No job records returned.</p> :
        <ul className="grid gap-1">{jobs.data.map(r => <li key={r.vmId} className="break-all"><code>{r.job.jobId || r.vmId}</code> · {r.job.lost ? "Lost" : r.job.completed ? "Completed" : "Not completed"} · {r.job.completed && !r.job.lost && Number.isSafeInteger(r.provenMinutes) && r.provenMinutes > 0 ? `Verified execution: ${r.provenMinutes} min` : "Execution time unverified"}</li>)}</ul>}
    </div>
    <Button variant="outline" size="sm" className="justify-self-start" disabled={slots.isFetching || jobs.isFetching} onClick={() => { void slots.refetch(); void jobs.refetch() }}>Refresh records</Button>
  </div>
}

export function RunnerPoolCard({ pid, pool: p, refresh }: { pid: string; pool: RunnerPool; refresh: () => Promise<void> }) {
  const [records, setRecords] = useState(false)
  const action = useMutation({ mutationFn: (op: 'resume' | 'drain' | 'delete') => changePool(pid, p.id, op), onSettled: refresh })
  const { resume, drain, remove } = poolActions(p)
  const note = p.operation === 'RESUME_PENDING' ? 'Resume pending. Wait for the controller to verify and activate the pool.'
    : p.operation === 'DELETE_PENDING' ? 'Delete pending. Quota is retained until cleanup is confirmed.' : p.operation
  return <section className="grid gap-2 rounded-lg border p-5 text-sm" aria-label={`Runner pool ${p.name}`}>
    <div className="flex flex-wrap items-center gap-2"><h3 className="font-semibold">{p.organization} / {p.name}</h3><StatusBadge status={p.state} /></div>
    {note && <p role="status">{note}</p>}
    {p.drainReason && <p role="status">{drainNotes[p.drainReason] ?? "The pool was drained automatically."}</p>}
    {!!p.bootFailures && <p role="status">{p.bootFailures >= 3 && "Degraded: new VM reservations are delayed. "}Consecutive boot timeouts: {p.bootFailures}.</p>}
    <p>{stateNotes[p.state] ?? "Unknown pool state. Refresh before making changes."}</p>
    <p>Private group: {p.group} · Workflow label: <code>{p.runsOn}</code></p>
    <p>Size per VM: {p.size.vcpus} vCPUs · {p.size.ramMb} MiB RAM · {p.size.diskGb} GiB disk</p>
    <p>Idle target: {p.minIdle} · Maximum VM slots: {p.max} · Longest job: {p.longestMinutes} min</p>
    <p>Assigned and waiting: {p.assignedWaiting}. This is not the total GitHub queue.</p>
    <div className="flex flex-wrap gap-2">
      {resume && <Button variant="outline" disabled={action.isPending} onClick={() => action.mutate('resume')}>Request resume</Button>}
      {drain && <Button variant="outline" disabled={action.isPending} onClick={() => action.mutate('drain')}>Drain pool</Button>}
      {remove && <Button variant="destructive" disabled={action.isPending} onClick={() => { if (window.confirm(`Delete ${p.name} from project ${pid}? Its quota is released only after cleanup.`)) action.mutate('delete') }}>Delete pool</Button>}
      <Button variant="outline" aria-expanded={records} onClick={() => setRecords(!records)}>{records ? 'Hide' : 'View'} slots and jobs</Button>
    </div>
    {action.isError && <p role="alert">{runnerError(action.error)}</p>}
    {action.isSuccess && !note && <p role="status">Request accepted. The pool state above is reported by the server.</p>}
    {records && <RunnerRecords pid={pid} id={p.id} />}
  </section>
}
