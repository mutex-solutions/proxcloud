// Coding tasks (/project/{pid}/coding): what the pages of the feature read, and the words of a task's state.
// A key's value and a task's text are never part of a query key: they stay in the form that holds them.
import { useRef } from "react"
import { useQuery } from "@tanstack/react-query"
import { ApiError, apiFetch } from "@/lib/api"
import type { ProjectService } from "@/lib/types"

export type CodingAgent = { id: string; title: string; keyKinds: string[]; modelRequired: boolean; modelFixed?: boolean }
export type CodingKeyKind = { id: string; title: string; help: string }
export type CodingPlace = { serviceId: string; name: string; agents: string[] }
export type CodingRepository = { id: number; fullName: string; defaultBranch: string; private: boolean }
export type CodingOptions = {
  agents: CodingAgent[]
  keyKinds: CodingKeyKind[]
  places: CodingPlace[] | null
  repositories: CodingRepository[] | null
  cpu: number
  memoryGiB: number
  minutes: { min: number; max: number; default: number }
}
export type CodingKey = { id: string; name: string; kind: string; createdAt: string }
export type CodingTask = {
  id: string
  title: string
  state: string
  reason?: string
  turn: number
  agent: string
  model?: string
  keyId: string
  repository: { id: number; fullName: string }
  branch: string
  minutes: number
  createdBy: string
  createdAt: string
  change?: { turn: number; digest: string; files: number; added: number; deleted: number }
  pull?: { number: number; url: string; branch: string; baseMoved?: boolean }
}

export type CodingMessage = { turn: number; from: "person" | "agent"; text: string; at: string }
export type CodingTaskDetail = CodingTask & {
  base?: string
  sandboxId?: string
  serviceId: string
  deadline?: string
  publishing?: boolean
  messages: CodingMessage[] | null
  error?: string
}
export type CodingWarning = { code: string; path: string; line: number }
export type CodingChange = {
  turn: number
  digest: string
  base: string
  patch: string
  files: { path: string; status: string; added: number; deleted: number }[]
  warnings: CodingWarning[]
  canPublish: boolean
  why: string
}

export const codingPath = (pid: string) => `/project/${encodeURIComponent(pid)}/coding`
export const codingKeysKey = (pid: string) => ["coding-keys", pid]
export const codingTasksKey = (pid: string) => ["coding-tasks", pid]
export const codingTaskPath = (pid: string, task: string) => `${codingPath(pid)}/tasks/${encodeURIComponent(task)}`
export const codingTaskLink = (pid: string, task: string) => `/p/${encodeURIComponent(pid)}/coding/${encodeURIComponent(task)}`
export const codingTaskKey = (pid: string, task: string) => ["coding-task", pid, task]
export const MAX_CODING_TEXT = 32 * 1024

// status is what StatusBadge takes the colour of the dot from.
type TaskState = { label: string; status: string; unfinished?: boolean }
const states: Record<string, TaskState> = {
  queued: { label: "Waiting to start", status: "PENDING", unfinished: true },
  starting: { label: "Starting the sandbox", status: "PENDING", unfinished: true },
  working: { label: "Agent is working", status: "RUNNING", unfinished: true },
  saving: { label: "Saving the change", status: "RUNNING", unfinished: true },
  ready: { label: "Ready to read", status: "AVAILABLE" },
  failed: { label: "Failed", status: "FAILED" },
  stopped: { label: "Stopped", status: "STOPPED" },
  published: { label: "Published on GitHub", status: "SUCCESS" },
}
export const taskState = (state: string): TaskState => states[state] ?? { label: state, status: state }

// The sandbox that a run gets there: the size of the options within the location's limits, and the GPU that its template
// brings. An agent's template has the agent's id as its name. Undefined while the location's catalog is not known.
export function sandboxShape(options: CodingOptions, service: ProjectService | undefined, agentId: string) {
  const template = service?.sandboxTemplates?.find((t) => t.name === agentId)
  const limits = service?.sandboxLimits
  if (!template || !limits) return undefined
  return {
    cpu: Math.min(options.cpu, limits.maxCpu ?? options.cpu),
    memoryGiB: Math.min(options.memoryGiB, limits.maxMemoryGiB ?? options.memoryGiB),
    gpu: template.gpu && { model: template.gpu.model, count: template.gpu.count || 1 },
  }
}

// The address comes from the API, which has it from GitHub: nothing else becomes a link.
export function pullUrl(task: CodingTask): string | undefined {
  const url = task.pull?.url
  if (!url?.startsWith("https://github.com/")) return undefined
  try {
    return new URL(url).origin === "https://github.com" ? url : undefined
  } catch { return undefined }
}

// For a DialogContent: a dialog opened without a DialogTrigger gives the focus back to what opened it.
export function useReturnFocus() {
  const opener = useRef<HTMLElement | null>(null)
  return {
    onOpenAutoFocus: () => {
      const at = document.activeElement as HTMLElement | null
      if (!at?.closest("[role=dialog]")) opener.current = at
    },
    onCloseAutoFocus: () => opener.current?.focus(),
  }
}

export function useCodingOptions(pid: string) {
  return useQuery({ queryKey: ["coding-options", pid], enabled: !!pid, queryFn: () => apiFetch<CodingOptions>(`${codingPath(pid)}/options`) })
}

export function useCodingKeys(pid: string) {
  return useQuery({ queryKey: codingKeysKey(pid), enabled: !!pid, queryFn: async () => (await apiFetch<CodingKey[] | null>(`${codingPath(pid)}/keys`)) ?? [] })
}

export function useCodingTasks(pid: string) {
  return useQuery({
    queryKey: codingTasksKey(pid),
    enabled: !!pid,
    queryFn: async () => (await apiFetch<CodingTask[] | null>(`${codingPath(pid)}/tasks`)) ?? [],
    refetchInterval: (q) => (q.state.data?.some((t) => taskState(t.state).unfinished) ? 5000 : false),
  })
}

export function isPrivateReadRefusal(error: Error | null) {
  return error instanceof ApiError && error.status < 500
}

function privateReadRetry(failures: number, error: Error) {
  return !isPrivateReadRefusal(error) && failures < 1
}

export function useCodingTask(pid: string, id: string) {
  return useQuery({
    queryKey: codingTaskKey(pid, id),
    queryFn: () => apiFetch<CodingTaskDetail>(codingTaskPath(pid, id)),
    gcTime: 0,
    retry: privateReadRetry,
    refetchOnReconnect: ({ state: { error } }) => !isPrivateReadRefusal(error),
    refetchInterval: ({ state: { data, error } }) => {
      if (isPrivateReadRefusal(error)) return false
      return data && (taskState(data.state).unfinished || data.publishing || data.sandboxId) ? 4000 : false
    },
  })
}

export function useCodingChange(pid: string, task: CodingTaskDetail) {
  const digest = task.change?.digest
  return useQuery({
    queryKey: ["coding-change", pid, task.id, digest, task.state],
    queryFn: () => apiFetch<CodingChange>(`${codingTaskPath(pid, task.id)}/change`),
    enabled: !!digest,
    gcTime: 0,
    retry: privateReadRetry,
  })
}
