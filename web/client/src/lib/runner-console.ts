import { useQuery } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api"

export type RunnerAccess = { purpose: string; organization: string }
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
