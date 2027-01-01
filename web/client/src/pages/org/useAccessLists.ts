import { useMemo } from "react"
import { useQuery, type UseQueryResult } from "@tanstack/react-query"
import { apiFetch, refused, retryUnlessRefused } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { useProjects } from "@/lib/hooks"
import type { AccessGrant, AccessGroup, Organization } from "@/lib/types"
import { memberName, type Rights } from "./access"
import { holds, useAccess } from "./useOrg"

export type Member = { sub: string; firstName?: string; lastName?: string; email?: string; role?: string; guest?: { homeTenantId: string } }

export const orgMembersQuery = (orgId = "") => ({
  queryKey: ["org-members", orgId],
  queryFn: () => apiFetch<Member[]>(`/organizations/${orgId}/members`),
  enabled: !!orgId,
  retry: retryUnlessRefused,
})

// GET /project/{id}/members → project.ProjectUser.
export type ProjectMember = Member & { userId?: string }
export const projectMembersQuery = (pid: string) => ({
  queryKey: ["project-members", pid],
  queryFn: () => apiFetch<ProjectMember[]>(`/project/${pid}/members`),
  enabled: !!pid,
  retry: retryUnlessRefused,
})

// What a project OWNER holds of a project's cloud resources.
const OWNER_RIGHTS = ["project:*"]

export type AccessLists = ReturnType<typeof useAccessLists>

// Access grants and groups, as far as the signed-in person may see them: pid and its organization, or the organization
// alone (pid ""). An API that does not tell the switch has no such routes: nothing is asked. Switched off, only a
// manager's lists are read, and shown while something is left to take away. The API decides (access_grants.go).
export function useAccessLists(pid: string, org?: Organization) {
  const sub = useAuth().user?.profile.sub
  const access = useAccess(pid, org)
  const { data: projects, error: projectsError } = useProjects()
  const here = projectsError ? undefined : projects?.find((p) => p.id === pid)
  const held = org && (!pid || here?.organizationId === org.id) ? org.currentUserPermissions : undefined
  const managesOrg = !!access && holds(held, "organization:manage_members")
  // The organization's owners and admins see every project; what anybody else's role holds counts in the projects they are in.
  const everywhere = org?.currentUserRole === "OWNER" || org?.currentUserRole === "ADMIN" ? held : undefined
  const projectRole = sub ? here?.memberships?.find((m) => m.sub === sub)?.role : undefined
  const own = projectRole === "OWNER" ? OWNER_RIGHTS : projectRole ? held : everywhere
  const rights = useMemo<Rights>(() => ({ project: own, organization: everywhere }), [own, everywhere])
  const managesProject = !!access && !!here && holds(own, "project:manage_members")
  const readsGroups = managesOrg || (!!access?.grants && holds(held, "organization:read"))
  const projectGrants = useQuery({
    queryKey: ["access-grants", "project", pid, sub],
    queryFn: () => apiFetch<AccessGrant[]>(`/project/${pid}/grants`),
    enabled: managesProject, retry: false, gcTime: 0,
  })
  const orgGrants = useQuery({
    queryKey: ["access-grants", "organization", org?.id, sub],
    queryFn: () => apiFetch<AccessGrant[]>(`/organizations/${org?.id}/grants`),
    enabled: managesOrg, retry: false, gcTime: 0,
  })
  const groups = useQuery({
    queryKey: ["access-groups", org?.id, sub],
    queryFn: () => apiFetch<AccessGroup[]>(`/organizations/${org?.id}/groups`),
    enabled: readsGroups, retry: false, gcTime: 0,
  })
  const listed = <T,>(allowed: boolean, q: UseQueryResult<T[]>) =>
    allowed && !refused(q.error) && (q.data ? !!access?.grants || q.data.length > 0 : q.isError) ? q : undefined
  return {
    on: !!access?.grants, grants: access?.grants, rights, managesOrg, managesProject,
    loading: projectGrants.isLoading || orgGrants.isLoading || groups.isLoading,
    project: listed(managesProject, projectGrants), organization: listed(managesOrg, orgGrants), groups: listed(readsGroups, groups),
    // To pick from: the list, and whether the person may not have it.
    groupList: groups, groupsHidden: !readsGroups || refused(groups.error),
  }
}

// Who access can be given to, by name. Who manages a project's members sees those, also without the right to read the
// organization's. Nobody gives access to themselves, so the signed-in person is left out.
export function usePeople(pid: string, orgId: string, managesProject: boolean) {
  const sub = useAuth().user?.profile.sub
  const members = useQuery(orgMembersQuery(orgId))
  const { data: inProject } = useQuery({ ...projectMembersQuery(pid), enabled: managesProject })
  const all = members.data
  const names = useMemo(() => {
    const of = (list: Member[] = []) => list.map((m) => [m.sub, m.email || memberName(m, m.sub)] as const)
    return { creators: new Map(of(all)), people: [...new Map([...of(inProject), ...of(all)])].filter(([id]) => id !== sub) }
  }, [all, inProject, sub])
  return { ...names, members, hidden: refused(members.error) }
}
