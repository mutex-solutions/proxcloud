import { useQuery } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api"
import { useAuth } from "@/lib/auth"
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

// Whether the person holds a permission on the project: as its owner, or by their role in the organization. Undefined until
// that is known. Only to hide or explain a control: the API decides.
export function useProjectRight(pid: string, key: string): boolean | undefined {
  const sub = useAuth().user?.profile.sub
  const { project } = useProject(pid)
  const { org } = useOrg(pid)
  if (project?.memberships?.some((m) => m.sub === sub && m.role === "OWNER")) return true
  return project && org && holds(org.currentUserPermissions, key)
}
