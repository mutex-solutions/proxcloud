import { useQuery } from "@tanstack/react-query"
import { ApiError, apiFetch } from "@/lib/api"
import type { CloudResource } from "@/lib/types"

// networkModes: per provider, the kinds of project network that the site offers to runner pools now.
export type RunnerAccess = { purpose: string; organization: string; networkModes?: Record<string, string[]> }
export const runnerProject = (pid: string) => `/project/${encodeURIComponent(pid)}`
export function useRunnerAccess(pid: string, enabled = true) {
  return useQuery({ queryKey: ["github-runners", pid], enabled: !!pid && enabled, retry: false, staleTime: 30_000,
    queryFn: () => apiFetch<RunnerAccess>(`${runnerProject(pid)}/github?purpose=runners`) })
}

// The grant read itself checks project manage and the separate runners-purpose registration.
// An empty organization offers linking, not pool access. Neither outcome proves admission.
export function runnerAccess(data?: RunnerAccess) {
  return data?.purpose === "runners" && typeof data.organization === "string" ? data : undefined
}

export type RunnerPlan = { name: string; organization: string; group: string; serviceId: string; flavorId: string; minIdle: number; max: number; longestMinutes: number; networkId?: string }
export type RunnerFlavor = { id: string; name: string; disk: number; extra_specs?: Record<string, string> }
export type RunnerPool = RunnerPlan & { id: string; state: string; operation?: string; drainReason?: string; bootFailures?: number; runsOn: string; assignedWaiting: number; networkMode?: string; vms?: { starting: number; idle: number; busy: number; removing: number }; capacityReason?: string; size: { vcpus: number; ramMb: number; diskGb: number } }
export type RunnerSlot = { id: string; state: string; reservedAt: string; deadline: string }
export type RunnerJob = { vmId: string; job: { runId: number; jobId: string; completed: boolean; lost: boolean; repository?: string; result?: string; waitSeconds?: number; io?: { readBytes: number; writtenBytes: number } }; provenMinutes: number }

export const poolPath = (pid: string, id: string) => `${runnerProject(pid)}/runner-pools/${encodeURIComponent(id)}`
export function changePool(pid: string, id: string, op: 'resume' | 'drain' | 'delete', send = apiFetch) {
  const base = poolPath(pid, id)
  // A successful 202 can have no body. Never treat a mutation response as a fresh pool snapshot.
  return op === 'delete' ? send(base, { method: 'DELETE' }) : send(`${base}/${op}`, { method: 'POST' })
}

export const runnerNetworkMode = (n: CloudResource) => n.data?.network?.dhcp ? 'project-dhcp' : 'project-static'

// Only the sizing changes here. The network goes along: a PUT without it moves the pool to the isolated network.
export function resizePool(pid: string, p: RunnerPool, size: RunnerPlan, send = apiFetch) {
  const body: RunnerPlan = { name: p.name, organization: p.organization, group: p.group, serviceId: p.serviceId,
    flavorId: size.flavorId, minIdle: size.minIdle, max: size.max, longestMinutes: size.longestMinutes, ...(p.networkId && { networkId: p.networkId }) }
  return send(poolPath(pid, p.id), { method: 'PUT', body })
}

export function poolActions(p: RunnerPool) {
  return {
    resume: p.state === 'PAUSED' && !p.operation,
    resize: p.state === 'PAUSED' && !p.operation,
    drain: (!p.operation && (p.state === 'ACTIVE' || p.state === 'BLOCKED')) || p.operation === 'RESUME_PENDING',
    remove: p.state === 'PAUSED' && !p.operation,
  }
}

export function runnerError(error: Error) {
  return error instanceof ApiError ? runnerHTTPError(error.status, error.message) : 'Runner data is unavailable. Refresh before trying again.'
}

export function runnerHTTPError(status: number, message: string) {
  if (status === 409 && /^Quota exceeded for (servers|vcpus|ramMb|diskGb): \d+ in use, \d+ requested, limit \d+$/.test(message)) {
    return `${message}. Reduce the pool maximum or ask for more quota.`
  }
  // Fixed sentences of the API about the chosen network. They tell what to change.
  if ((status === 400 || status === 409) && /^Runner network [\w ,.:/()]+$/.test(message)) return message
  switch (status) {
    case 400: return 'The pool settings are invalid. Check the name, private group, size and limits.'
    case 401: case 403: return 'Access refused. Check your sign-in, project manage permission and billing status.'
    case 404: return 'The pool or runner service is no longer available in this project.'
    case 409: return 'Request conflicted with the current pool. Refresh the pool, check its name and wait for cleanup before retrying.'
    case 429: return 'The request was limited. Check the maximum against project quota and wait before retrying.'
    case 503: return 'Admission unavailable. Ask your operator to check the private group, site capacity and runner image.'
    default: return 'The runner service could not confirm the request. Refresh before retrying.'
  }
}
