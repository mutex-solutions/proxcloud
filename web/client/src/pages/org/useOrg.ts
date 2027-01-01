import { useQuery } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api"
import { useProject, useUIMenu } from "@/lib/hooks"
import type { Organization } from "@/lib/types"

// rbac.Matches of the API: whether one of the granted patterns covers the permission.
export const holds = (granted: string[] = [], key: string) =>
  granted.some((p) => p === "*" || p === key || (p.endsWith(":*") && key.startsWith(p.slice(0, -1))))

// What the operator has switched on. Undefined: an older API that does not say it, or not read yet. The project's menu
// needs the right to read cloud resources; somebody who only manages members has it from the organization.
export function useAccess(pid: string, org?: Organization) {
  const menu = useUIMenu(pid).data?.access
  return menu ?? org?.access
}

export const useOrganizations = (options: { retryOnMount?: boolean } = {}) => useQuery({
  ...options,
  queryKey: ["organizations"],
  queryFn: () => apiFetch<Organization[]>("/organizations"),
})

// Resolve the org that owns this project (fall back to the first org the user belongs to).
export function useOrg(pid: string) {
  const { project } = useProject(pid)
  const orgs = useOrganizations()
  const org = orgs.data?.find((o) => o.id === project?.organizationId) ?? orgs.data?.[0]
  return { org, isLoading: orgs.isLoading, error: orgs.error }
}
