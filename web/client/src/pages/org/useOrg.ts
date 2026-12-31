import { useQuery } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api"
import { useProject } from "@/lib/hooks"
import type { Organization } from "@/lib/types"

// rbac.Matches of the API: whether one of the granted patterns covers the permission.
export const holds = (granted: string[] = [], key: string) =>
  granted.some((p) => p === "*" || p === key || (p.endsWith(":*") && key.startsWith(p.slice(0, -1))))

// Resolve the org that owns this project (fall back to the first org the user belongs to).
export function useOrg(pid: string) {
  const { project } = useProject(pid)
  const orgs = useQuery({
    queryKey: ["organizations"],
    queryFn: () => apiFetch<Organization[]>("/organizations"),
  })
  const org = orgs.data?.find((o) => o.id === project?.organizationId) ?? orgs.data?.[0]
  return { org, isLoading: orgs.isLoading, error: orgs.error }
}
