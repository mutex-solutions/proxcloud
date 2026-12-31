import { useQuery } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api"
import type { BuildsGrant, FunctionBuild, SourceChoice } from "@/lib/function-builds"

export const functionPath = (pid: string, id: string) => `/project/${encodeURIComponent(pid)}/functions/${encodeURIComponent(id)}`

export function requestBuildChange(pid: string, id: string, op: "manual" | "save" | "disconnect" | "endFollow", source?: SourceChoice, send = apiFetch) {
  const base = functionPath(pid, id)
  if (op === "manual") return send(`${base}/builds`, { method: "POST" })
  if (op === "save" && !source) throw new Error("Choose a connected repository and branch.")
  return send(base, { method: "PATCH", body: op === "endFollow" ? { imageFollow: null } : { source: op === "disconnect" ? null : source } })
}

export function useBuildsGrant(pid: string) {
  return useQuery({ queryKey: ["github-builds", pid], enabled: !!pid, retry: false,
    queryFn: () => apiFetch<BuildsGrant>(`/project/${encodeURIComponent(pid)}/github?purpose=builds`) })
}

export function useBranches(pid: string, linkId?: string, repositoryId?: number) {
  return useQuery({ queryKey: ["github-branches", pid, linkId, repositoryId], enabled: !!pid && !!linkId && !!repositoryId, retry: false,
    queryFn: async () => (await apiFetch<{ branches: string[] }>(`/project/${encodeURIComponent(pid)}/github/branches?${new URLSearchParams({ linkId: linkId!, repositoryId: String(repositoryId) })}`)).branches })
}

export function useBuildHistory(pid: string, id: string | undefined, enabled: boolean, watching: boolean) {
  return useQuery({ queryKey: ["function-builds", pid, id], retry: false, enabled: !!id && enabled,
    queryFn: () => apiFetch<FunctionBuild[]>(`${functionPath(pid, id!)}/builds`),
    refetchInterval: q => watching && q.state.status === "success" ? 5000 : false })
}
