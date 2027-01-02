import { useMemo, useState } from "react"
import { useSearchParams } from "react-router-dom"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import { Copy, Mail, MoreHorizontal, Trash2, UserPlus, Users } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { EmptyState } from "@/components/empty-state"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import {
  DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  Select, SelectContent, SelectItem, SelectTrigger, SelectValue,
} from "@/components/ui/select"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { apiFetch, refused, retryUnlessRefused } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { fmtDateTime, roleLabel } from "@/lib/format"
import { useProjectId, useProjects } from "@/lib/hooks"
import type { Organization, Project } from "@/lib/types"
import { AccessGrants } from "./AccessGrants"
import { AccessTokens, type ProjectToken, type ServiceAccount } from "./AccessTokens"
import { BASIC, memberName, offeredRoles, withSelected } from "./access"
import { Groups } from "./Groups"
import { ManagedOrganizations } from "./ManagedOrganizations"
import { MemberTokens, ServiceAccounts } from "./ServiceAccounts"
import { orgMembersQuery, projectMembersQuery, useAccessLists, type Member, type ProjectMember } from "./useAccessLists"
import { holds, useOrg } from "./useOrg"

type OrgRole = { id: string; name: string; expandedPermissions: string[]; builtIn: boolean }

// GET /project-invites/project/{pid} → the pending invitations the caller may see: all of them for a project
// admin, their own otherwise. Each carries its link: mailConfigured says only whether a mail was handed to a
// gateway, not that it arrived.
type PendingInvite = { id: string; email: string; expiresAt?: string; mailConfigured?: boolean; inviteUrl?: string }
type PendingInvites = { mailConfigured: boolean; invites: PendingInvite[] }
// GET /organizations/{id}/invites → the organization's pending invitations, for whoever may manage its members.
// projectIds null: every project that the sender can see when it is accepted (an invitation made without a pick).
type OrgInvite = PendingInvite & { role?: string; projectIds?: string[] | null }

const NO_MAIL =
  "This site sends no email. Copy the invitation link and send it to your teammate yourself. They can also sign in with the invited address: the invitation is then waiting on their start page."

function CopyLink({ url }: { url: string }) {
  return (
    <Button
      variant="outline"
      size="sm"
      onClick={async () => {
        // navigator.clipboard is absent on a plain-http site and writeText can be refused: show the link instead.
        try {
          await navigator.clipboard.writeText(url)
          toast.success("Invitation link copied")
        } catch {
          toast.error(`Couldn't copy the link. Select and copy it: ${url}`, { duration: 30000 })
        }
      }}
    >
      <Copy className="size-4" /> Copy link
    </Button>
  )
}

const BASIC_HINT = "Sees nothing until you give access."

export default function MembersPage() {
  const pid = useProjectId()
  const sub = useAuth().user?.profile.sub
  const [search, setSearch] = useSearchParams()
  const accountId = search.get("serviceAccount")
  // ?tab= opens a tab. The choice then lives here, until another project is opened: the page then starts again.
  const [chosen, setTab] = useState(search.get("tab") ?? "members")
  const tab = accountId ? "accounts" : chosen
  const chooseTab = (value: string) => {
    setTab(value)
    if (accountId || search.has("tab")) {
      const next = new URLSearchParams(search)
      next.delete("serviceAccount")
      next.delete("accountTab")
      next.delete("tab")
      setSearch(next, { replace: true })
    }
  }
  const { org, isLoading: orgLoading, error: orgError } = useOrg(pid)

  const { data: members, isLoading, error } = useQuery(orgMembersQuery(org?.id))

  const { data: allProjects, error: projectsError } = useProjects()
  const orgProjects = useMemo(() => (allProjects ?? []).filter((p) => p.organizationId === org?.id), [allProjects, org?.id])
  const creators = useMemo(() => new Map(members?.map((m) => [m.sub, m.email || memberName(m, m.sub)])), [members])

  // Organization permissions apply only to its own projects. Project owners also hold iam:manage.
  const orgIAM = !orgError && org?.currentUserPermissions?.some((p) => p === "*" || p === "iam:*" || p === "iam:manage")
  const managed = projectsError ? [] : (allProjects ?? []).filter((p) => sub && (
    (orgIAM && p.organizationId === org?.id) || p.memberships?.some((m) => m.sub === sub && m.role === "OWNER")
  ))
  const canManage = managed.some((p) => p.id === pid)
  // Role options = built-ins + this org's custom roles (GET /organizations/{id}/roles).
  const { data: roles } = useQuery({
    queryKey: ["org-roles", org?.id],
    queryFn: () => apiFetch<OrgRole[]>(`/organizations/${org?.id}/roles`),
    enabled: !!org?.id,
    retry: retryUnlessRefused,
  })
  // Whether the signed-in person may give, change and take away the project role OWNER here: a project OWNER holds what
  // the organization role ADMIN does. The API decides (project.Policy.OwnerCheck).
  const here = projectsError ? undefined : allProjects?.find((p) => p.id === pid)
  const mayOwn = !!here && !!sub && (
    !!here.memberships?.some((m) => m.sub === sub && m.role === "OWNER")
    || (!orgError && !!org && here.organizationId === org.id
      && !!roles?.find((r) => r.builtIn && r.name === "ADMIN")?.expandedPermissions.every((key) => holds(org.currentUserPermissions, key)))
  )
  const accounts = useQuery({
    queryKey: ["service-accounts", pid, sub],
    queryFn: () => apiFetch<ServiceAccount[]>(`/project/${pid}/service-accounts`),
    enabled: canManage,
    retry: false,
    gcTime: 0,
  })
  const unavailable = refused(accounts.error)
  const visibleAccounts = canManage && !unavailable && accounts.data

  // Only a signed-in customer can list their tokens. Older APIs have no such route.
  const tokens = useQuery({
    queryKey: ["project-access-tokens", pid, sub],
    queryFn: () => apiFetch<ProjectToken[]>(`/project/${pid}/access-tokens`),
    enabled: !!pid && !!sub,
    retry: false,
    gcTime: 0,
  })
  const denied = refused(tokens.error)
  const available = !denied && tokens.data

  const access = useAccessLists(pid, orgError ? undefined : org)
  const givesAccess = !!access.project || !!access.organization

  const tabs = [
    ["members", "Members", true], ["tokens", "Access tokens", !!available], ["accounts", "Service accounts", !!visibleAccounts],
    ["access", "Access", givesAccess], ["groups", "Groups", !!access.groups],
  ] as const
  const shown = tabs.filter(([, , on]) => on)
  return (
    <Tabs value={shown.some(([value]) => value === tab) ? tab : "members"} onValueChange={chooseTab} className="gap-4">
      {shown.length > 1 && (
        <TabsList variant="line" aria-label="Project access" className="max-w-full flex-wrap justify-start gap-y-3">
          {shown.map(([value, label]) => <TabsTrigger key={value} value={value}>{label}</TabsTrigger>)}
        </TabsList>
      )}
      {tokens.error && !denied && (
        <p role="alert" className="text-sm text-destructive-text">
          Could not load access tokens: {tokens.error.message} <Button variant="outline" size="sm" onClick={() => void tokens.refetch()}>Retry</Button>
        </p>
      )}
      {canManage && accounts.error && !unavailable && (
        <p role="alert" className="text-sm text-destructive-text">
          Could not load service accounts: {accounts.error.message} <Button variant="outline" size="sm" onClick={() => void accounts.refetch()}>Retry</Button>
        </p>
      )}
      <TabsContent value="members">
        <Members key={`${pid}:${sub}`} org={org} roles={roles} grants={access.grants} members={members} isLoading={orgLoading || isLoading} err={orgError ?? error}
          mayOwn={mayOwn} orgProjects={orgProjects} managed={unavailable ? managed.filter((p) => p.id !== pid) : managed} />
      </TabsContent>
      {visibleAccounts && (
        <TabsContent value="accounts">
          <ServiceAccounts key={`${pid}:${sub}`} pid={pid} accounts={visibleAccounts} creators={creators} refresh={() => void accounts.refetch()}
            accountId={accountId} back={() => chooseTab("accounts")} />
        </TabsContent>
      )}
      {available && (
        <TabsContent value="tokens">
          <AccessTokens key={`${pid}:${sub}`} pid={pid} tokens={available} refresh={() => void tokens.refetch()} />
        </TabsContent>
      )}
      {givesAccess && (
        <TabsContent value="access">
          <AccessGrants key={`${pid}:${sub}`} pid={pid} orgId={org?.id ?? ""} lists={access} />
        </TabsContent>
      )}
      {org && access.groups && (
        <TabsContent value="groups">
          <Groups key={`${org.id}:${sub}`} pid={pid} org={org} lists={access} groups={access.groups} />
        </TabsContent>
      )}
      <ManagedOrganizations />
    </Tabs>
  )
}

// grants: whether the operator lets access be given, and with it the role Basic.
function Members({ org, roles, grants, members, isLoading, err, mayOwn, orgProjects, managed }: {
  org?: Organization; roles?: OrgRole[]; grants?: boolean; members?: Member[]; isLoading: boolean; err: Error | null; mayOwn: boolean; orgProjects: Project[]; managed: Project[]
}) {
  const pid = useProjectId()
  const qc = useQueryClient()
  const viewer = useAuth().user?.profile.sub
  // Who manages the members without organization:read may not list the roles: the built-in ones then.
  const roleNames = useMemo(() => roles ? offeredRoles(roles, grants).map((r) => r.name)
    : ["OWNER", "ADMIN", "MEMBER", ...(grants ? [BASIC] : [])], [roles, grants])

  // Project members for THIS project.
  const projectMembers = useQuery(projectMembersQuery(pid))

  // Pending invitations of THIS project. A caller who may not see the project's invitations gets none.
  const pending = useQuery({
    queryKey: ["project-invites", pid],
    queryFn: () => apiFetch<PendingInvites>(`/project-invites/project/${pid}`),
    enabled: !!pid,
    retry: retryUnlessRefused,
  })
  // Somebody who only has given access to the project does not see who is in it, and invites nobody.
  const outside = refused(projectMembers.error)

  // Pending invitations of the organization. Anyone without organization:manage_members gets 403: no section.
  // Nor after a later read that fails: the query keeps the rows of its last good read, hence isError at the section.
  const orgPending = useQuery({
    queryKey: ["org-invites", org?.id],
    queryFn: () => apiFetch<OrgInvite[]>(`/organizations/${org?.id}/invites`),
    enabled: !!org?.id,
    retry: false,
  })
  const projectNames = (ids?: string[] | null) =>
    ids == null ? "Every project the sender can see" : ids.map((id) => orgProjects.find((p) => p.id === id)?.name ?? id).join(", ") || "None"

  const [inviteOpen, setInviteOpen] = useState(false)
  const [email, setEmail] = useState("")
  // The invitation just made on a site without mail: the dialog stays open to hand over its link.
  const [created, setCreated] = useState<PendingInvite | null>(null)
  const [revoking, setRevoking] = useState<PendingInvite | null>(null)
  const [addOpen, setAddOpen] = useState(false)
  const [addEmail, setAddEmail] = useState("")
  const [pickedRole, setAddRole] = useState("MEMBER")
  // A role that is no longer offered, as Basic once the operator has switched access off, has to be chosen anew.
  const addRole = roleNames.includes(pickedRole) ? pickedRole : ""
  const [addProjects, setAddProjects] = useState<string[]>([])
  const [orgRevoking, setOrgRevoking] = useState<OrgInvite | null>(null)
  // A failed read hides the section, and the confirmation of one of its rows goes with it: dropped, not only hidden,
  // so the next good read does not bring it back.
  if (orgRevoking && orgPending.isError) setOrgRevoking(null)
  // The organization invitation just made on a site without mail: the dialog stays open to hand over its link.
  const [orgCreated, setOrgCreated] = useState<PendingInvite | null>(null)
  const [removing, setRemoving] = useState<Member | null>(null)
  const [pmAddOpen, setPmAddOpen] = useState(false)
  const [pmSub, setPmSub] = useState("")
  const [pmRole, setPmRole] = useState("MEMBER")
  const [pmRemoving, setPmRemoving] = useState<ProjectMember | null>(null)

  // Both the project owner flag and organization permissions can change when I give up a role.
  const refreshAccess = (sub: string) => {
    if (sub !== viewer) return
    void qc.invalidateQueries({ queryKey: ["projects"] })
    void qc.invalidateQueries({ queryKey: ["organizations"] })
  }
  const invalidateOrg = () => void qc.invalidateQueries({ queryKey: ["org-members", org?.id] })
  const invalidateProject = () => void qc.invalidateQueries({ queryKey: ["project-members", pid] })

  const invite = useMutation({
    // POST /project-invites/invite {email, projectId} → 202 with the invitation (mail + audit).
    mutationFn: () =>
      apiFetch<PendingInvite | undefined>(`/project-invites/invite`, { method: "POST", body: { email: email.trim(), projectId: pid } }),
    onSuccess: (inv) => {
      void qc.invalidateQueries({ queryKey: ["project-invites", pid] })
      if (inv?.inviteUrl && !inv.mailConfigured) {
        setCreated(inv) // no mail went out: saying "sent" would be the old dead end
        return
      }
      toast.success(`Invitation sent to ${email.trim()}`)
      setInviteOpen(false)
      setEmail("")
    },
    onError: (e: Error) => toast.error(e.message),
  })

  const revoke = useMutation({
    // DELETE /project-invites/project/{pid}/{inviteId}: the link stops working.
    mutationFn: (id: string) => apiFetch(`/project-invites/project/${pid}/${id}`, { method: "DELETE" }),
    onSuccess: () => {
      toast.success("Invitation revoked")
      setRevoking(null)
      void qc.invalidateQueries({ queryKey: ["project-invites", pid] })
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const closeInvite = (open: boolean) => {
    setInviteOpen(open)
    if (!open) {
      setCreated(null)
      setEmail("")
    }
  }

  const addMember = useMutation({
    // POST /organizations/{id}/member {email, role, projectIds} → 202 with an invitation, the same answer for
    // any address. The person joins the organization and the picked projects when they accept.
    mutationFn: () =>
      apiFetch<PendingInvite | undefined>(`/organizations/${org?.id}/member`, {
        method: "POST",
        body: { email: addEmail.trim(), role: addRole, projectIds: addRole === BASIC ? [] : addProjects },
      }),
    onSuccess: (inv) => {
      void qc.invalidateQueries({ queryKey: ["org-invites", org?.id] })
      if (inv?.inviteUrl && !inv.mailConfigured) {
        setOrgCreated(inv)
        return
      }
      toast.success(`Invitation sent to ${addEmail.trim()}`)
      closeAdd(false)
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const closeAdd = (open: boolean) => {
    setAddOpen(open)
    if (!open) {
      setOrgCreated(null)
      setAddEmail("")
    }
  }

  const orgRevoke = useMutation({
    // DELETE /organizations/{id}/invites/{inviteId}: the link stops working.
    mutationFn: (id: string) => apiFetch(`/organizations/${org?.id}/invites/${id}`, { method: "DELETE" }),
    onSuccess: () => {
      toast.success("Invitation revoked")
      setOrgRevoking(null)
      void qc.invalidateQueries({ queryKey: ["org-invites", org?.id] })
    },
    onError: (e: Error) => toast.error(e.message),
  })

  const changeRole = useMutation({
    // PUT /organizations/{id}/member/{sub}/role {role}.
    mutationFn: ({ sub, role }: { sub: string; role: string }) =>
      apiFetch(`/organizations/${org?.id}/member/${sub}/role`, { method: "PUT", body: { role } }),
    onSuccess: (_, { sub }) => {
      refreshAccess(sub)
      toast.success("Role updated")
      invalidateOrg()
    },
    onError: (e: Error) => {
      toast.error(e.message)
      invalidateOrg() // reset the select to the server value
    },
  })

  const remove = useMutation({
    mutationFn: (sub: string) => apiFetch(`/organizations/${org?.id}/member/${sub}`, { method: "DELETE" }),
    onSuccess: (_, sub) => {
      refreshAccess(sub)
      toast.success("Member removed")
      setRemoving(null)
      invalidateOrg()
      // What was given to them goes with them.
      void qc.invalidateQueries({ queryKey: ["access-grants"] })
      void qc.invalidateQueries({ queryKey: ["access-groups"] })
    },
    onError: (e: Error) => toast.error(e.message),
  })

  const addProjectMember = useMutation({
    // POST /project/{id}/members {userSub, role}.
    mutationFn: () =>
      apiFetch(`/project/${pid}/members`, { method: "POST", body: { userSub: pmSub, role: pmRole } }),
    onSuccess: () => {
      toast.success("Member added to project")
      setPmAddOpen(false)
      setPmSub("")
      invalidateProject()
    },
    onError: (e: Error) => toast.error(e.message),
  })

  const changeProjectRole = useMutation({
    // PUT /project/{id}/members/{sub}/role {role} — OWNER (project admin) or MEMBER.
    mutationFn: ({ sub, role }: { sub: string; role: string }) =>
      apiFetch(`/project/${pid}/members/${encodeURIComponent(sub)}/role`, { method: "PUT", body: { role } }),
    onSuccess: (_, { sub }) => {
      refreshAccess(sub)
      toast.success("Project role updated")
      invalidateProject()
    },
    onError: (e: Error) => {
      toast.error(e.message)
      invalidateProject() // reset the select to the server value
    },
  })

  const removeProjectMember = useMutation({
    // DELETE /project/{id}/members?sub=… (sub passed as a query param).
    mutationFn: (sub: string) =>
      apiFetch(`/project/${pid}/members?sub=${encodeURIComponent(sub)}`, { method: "DELETE" }),
    onSuccess: (_, sub) => {
      refreshAccess(sub)
      toast.success("Member removed from project")
      setPmRemoving(null)
      invalidateProject()
    },
    onError: (e: Error) => toast.error(e.message),
  })

  // Org members not yet on this project — candidates for the project-member add.
  const projectSubs = new Set((projectMembers.data ?? []).map((m) => m.sub))
  const addCandidates = (members ?? []).filter((m) => !projectSubs.has(m.sub))

  const changeRoleMutate = changeRole.mutate
  const changeRolePending = changeRole.isPending
  const orgColumns = useMemo<ColumnDef<Member, any>[]>(
    () => [
      {
        id: "name",
        accessorFn: (m) => memberName(m),
        header: sortableHeader("Name"),
        cell: ({ getValue, row }) => (
          <span className="font-medium">
            {getValue()}
            {row.original.guest && <Badge className="ml-2" variant="outline" title="Account of another Microsoft tenant">Guest</Badge>}
          </span>
        ),
      },
      {
        id: "email",
        accessorFn: (m) => m.email ?? "",
        header: sortableHeader("Email"),
        cell: ({ getValue }) => <span className="text-sm">{getValue() || "—"}</span>,
      },
      // A member is a name and an email. Their user ID is for support and the API: it is copied from
      // the row's menu, not read in a column.
      {
        id: "role",
        accessorFn: (m) => m.role ?? "",
        header: sortableHeader("Role"),
        cell: ({ row }) => {
          const m = row.original
          return (<>
            <Select
              value={m.role ?? ""}
              onValueChange={(role) => changeRoleMutate({ sub: m.sub, role })}
              disabled={changeRolePending}
            >
              <SelectTrigger className="h-8 w-36" size="sm" aria-label={`Role for ${m.email ?? m.sub}`}>
                <SelectValue placeholder="Set role" />
              </SelectTrigger>
              <SelectContent>
                {withSelected(roleNames, m.role).map((r) => (
                  <SelectItem key={r} value={r}>
                    {roleLabel(r)}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            {m.role === BASIC && <p className="mt-1 text-xs text-muted-foreground">{BASIC_HINT}</p>}
          </>)
        },
      },
      {
        id: "actions",
        header: () => null,
        enableSorting: false,
        cell: ({ row }) => {
          const m = row.original
          return (
            <div className="text-right" onClick={(e) => e.stopPropagation()}>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="ghost" size="icon-sm" aria-label={`Actions for ${m.email ?? m.sub}`}>
                    <MoreHorizontal className="size-4" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  <DropdownMenuItem
                    onClick={async () => {
                      try {
                        await navigator.clipboard.writeText(m.sub)
                        toast.success("User ID copied")
                      } catch {
                        toast.error(`Couldn't copy. Select and copy it: ${m.sub}`, { duration: 30000 })
                      }
                    }}
                  >
                    <Copy className="size-4" /> Copy user ID
                  </DropdownMenuItem>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem variant="destructive" onClick={() => setRemoving(m)}>
                    <Trash2 className="size-4" /> Remove
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          )
        },
      },
    ],
    // mutate is referentially stable; setRemoving is a stable setter.
    [roleNames, changeRoleMutate, changeRolePending],
  )

  const changeProjectRoleMutate = changeProjectRole.mutate
  const changeProjectRolePending = changeProjectRole.isPending
  const projectColumns = useMemo<ColumnDef<ProjectMember, any>[]>(
    () => [
      {
        id: "name",
        accessorFn: (m) => memberName(m),
        header: sortableHeader("Name"),
        cell: ({ getValue }) => <span className="font-medium">{getValue()}</span>,
      },
      {
        id: "email",
        accessorFn: (m) => m.email ?? "",
        header: sortableHeader("Email"),
        cell: ({ getValue }) => <span className="text-sm">{getValue() || "—"}</span>,
      },
      {
        id: "role",
        accessorFn: (m) => m.role ?? "",
        header: sortableHeader("Role"),
        cell: ({ row }) => {
          const m = row.original
          return (
            <Select
              value={m.role ?? ""}
              onValueChange={(role) => changeProjectRoleMutate({ sub: m.sub, role })}
              disabled={changeProjectRolePending || (m.role === "OWNER" && !mayOwn)}
            >
              <SelectTrigger className="h-8 w-32" size="sm" aria-label={`Project role for ${m.email ?? m.sub}`}>
                <SelectValue placeholder="Set role" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="MEMBER">{roleLabel("MEMBER")}</SelectItem>
                {mayOwn || m.role === "OWNER" ? <SelectItem value="OWNER">{roleLabel("OWNER")}</SelectItem> : null}
              </SelectContent>
            </Select>
          )
        },
      },
      {
        id: "actions",
        header: () => null,
        enableSorting: false,
        cell: ({ row }) => {
          const m = row.original
          // The API removes an owner only once they left the organization; any other is made a member first.
          const demoteFirst = m.role === "OWNER" && mayOwn && !!members?.some((o) => o.sub === m.sub)
          return (
            <div className="text-right" onClick={(e) => e.stopPropagation()}>
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="ghost" size="icon-sm" aria-label={`Actions for ${m.email ?? m.sub}`}>
                    <MoreHorizontal className="size-4" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  <DropdownMenuItem
                    variant="destructive"
                    disabled={demoteFirst || (m.role === "OWNER" && !mayOwn)}
                    onClick={() => setPmRemoving(m)}
                  >
                    <Trash2 className="size-4" /> {demoteFirst ? "Remove (set the role to Member first)" : "Remove"}
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          )
        },
      },
    ],
    // mutate is referentially stable; setPmRemoving is a stable setter.
    [members, mayOwn, changeProjectRoleMutate, changeProjectRolePending],
  )

  return (
    <>
      <PageHeader
        title="Members"
        eyebrow="Organization"
        description={org?.name ? `People in the ${org.name} organization.` : "People in this organization."}
        actions={
          <>
            {!outside && <Button size="sm" variant="outline" onClick={() => setInviteOpen(true)} disabled={!org}>
              <Mail className="size-4" /> Invite by email
            </Button>}
            {holds(org?.currentUserPermissions, "organization:manage_members") && <Button
              size="sm"
              onClick={() => {
                setAddProjects(pid ? [pid] : [])
                setAddOpen(true)
              }}
            >
              <UserPlus className="size-4" /> Invite to organization
            </Button>}
          </>
        }
      />

      {refused(err) ? (
        <EmptyState icon={Users} title="You do not see the members of this organization"
          hint="Your role in it does not include them. Ask somebody who manages the members if you need to." />
      ) : !isLoading && !err && !members?.length ? (
        <EmptyState icon={Users} title="No members" hint="Invite teammates to collaborate on this project." />
      ) : (
        <DataTable
          columns={orgColumns}
          data={members}
          isLoading={isLoading}
          error={err}
          searchPlaceholder="Search members…"
          getRowId={(m) => m.sub}
        />
      )}

      {/* Pending invitations of the organization: what "Invite to organization" made and nobody has accepted yet. */}
      {orgPending.data && !orgPending.isError ? (
        <div className="mt-8" data-testid="pending-org-invites">
          <div className="mb-3">
            <h2 className="font-display text-lg font-semibold">Pending organization invitations</h2>
            <p className="text-sm text-muted-foreground">
              Invitations to the organization that are not accepted yet. An invitation expires 7 days after it is made.
            </p>
          </div>
          {!orgPending.data.length ? (
            <p className="border border-dashed p-6 text-center text-sm text-muted-foreground">No pending invitations.</p>
          ) : (
            <div className="overflow-hidden border bg-card">
              <Table>
                <TableHeader>
                  <TableRow className="hover:bg-transparent">
                    <TableHead>Email</TableHead>
                    <TableHead>Role</TableHead>
                    <TableHead>Projects</TableHead>
                    <TableHead>Expires</TableHead>
                    <TableHead className="text-right">Actions</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {orgPending.data.map((inv) => (
                    <TableRow key={inv.id}>
                      <TableCell className="text-sm">{inv.email}</TableCell>
                      <TableCell className="text-sm">{roleLabel(inv.role ?? "")}</TableCell>
                      <TableCell className="text-sm">{projectNames(inv.projectIds)}</TableCell>
                      <TableCell className="text-sm text-muted-foreground">{fmtDateTime(inv.expiresAt)}</TableCell>
                      <TableCell>
                        <div className="flex justify-end gap-2">
                          {inv.inviteUrl ? <CopyLink url={inv.inviteUrl} /> : null}
                          <Button
                            variant="outline"
                            size="sm"
                            onClick={() => setOrgRevoking(inv)}
                            aria-label={`Revoke the organization invitation of ${inv.email}`}
                          >
                            <Trash2 className="size-4" /> Revoke
                          </Button>
                        </div>
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
          )}
        </div>
      ) : null}

      {/* Project members — membership of THIS project only. */}
      {!outside && <div className="mt-8">
        <div className="mb-3 flex items-end justify-between gap-4">
          <div>
            <h2 className="font-display text-lg font-semibold">Project members</h2>
            <p className="text-sm text-muted-foreground">People with access to this project.</p>
          </div>
          <Button
            size="sm"
            variant="outline"
            onClick={() => {
              setPmSub(addCandidates[0]?.sub ?? "")
              setPmRole("MEMBER")
              setPmAddOpen(true)
            }}
            disabled={!pid}
          >
            <UserPlus className="size-4" /> Add to project
          </Button>
        </div>
        {!projectMembers.isLoading && !projectMembers.error && !projectMembers.data?.length ? (
          <EmptyState icon={Users} title="No project members" hint="Add an organization member to this project." />
        ) : (
          <DataTable
            columns={projectColumns}
            data={projectMembers.data}
            isLoading={projectMembers.isLoading}
            error={projectMembers.error as Error | null}
            searchPlaceholder="Search members…"
            getRowId={(m) => m.sub}
          />
        )}
      </div>}

      {/* Pending invitations of this project: what "Invite by email" made and nobody has accepted yet. */}
      {!outside && <div className="mt-8" data-testid="pending-invites">
        <div className="mb-3">
          <h2 className="font-display text-lg font-semibold">Pending invitations</h2>
          <p className="text-sm text-muted-foreground">
            Invitations to this project that are not accepted yet. An invitation expires 24 hours after it is made.
          </p>
        </div>
        {pending.data && !pending.data.mailConfigured ? (
          <p className="mb-3 border bg-muted/50 px-3 py-2 text-sm" data-testid="no-mail-notice">
            {NO_MAIL}
          </p>
        ) : null}
        {pending.isLoading ? null : pending.error ? (
          <p className="text-sm text-muted-foreground">{(pending.error as Error).message}</p>
        ) : !pending.data?.invites?.length ? (
          <p className="border border-dashed p-6 text-center text-sm text-muted-foreground">No pending invitations.</p>
        ) : (
          <div className="overflow-hidden border bg-card">
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead>Email</TableHead>
                  <TableHead>Expires</TableHead>
                  <TableHead className="text-right">Actions</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {pending.data.invites.map((inv) => (
                  <TableRow key={inv.id}>
                    <TableCell className="text-sm">{inv.email}</TableCell>
                    <TableCell className="text-sm text-muted-foreground">{fmtDateTime(inv.expiresAt)}</TableCell>
                    <TableCell>
                      <div className="flex justify-end gap-2">
                        {inv.inviteUrl ? <CopyLink url={inv.inviteUrl} /> : null}
                        <Button variant="outline" size="sm" onClick={() => setRevoking(inv)} aria-label={`Revoke the invitation of ${inv.email}`}>
                          <Trash2 className="size-4" /> Revoke
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
      </div>}

      {/* Invite by email (project invite — works for people without an account yet). */}
      <Dialog open={inviteOpen} onOpenChange={closeInvite}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Invite by email</DialogTitle>
            <DialogDescription>
              Invite someone to join this project. They accept after signing in with this email address, which their
              account must have verified. The invite expires in 24 hours.
            </DialogDescription>
          </DialogHeader>
          {created ? (
            <div className="grid gap-3" data-testid="invite-link">
              <p className="text-sm">
                The invitation for <span className="font-medium">{created.email}</span> is made, but no email was sent.{" "}
                {NO_MAIL}
              </p>
              <div className="flex items-center gap-2 bg-muted p-2 font-mono text-xs break-all">
                <span className="flex-1">{created.inviteUrl}</span>
              </div>
            </div>
          ) : (
            <div>
              <Label className="mb-1.5 block" htmlFor="invite-email">Email</Label>
              <Input
                id="invite-email"
                type="email"
                autoComplete="email"
                placeholder="teammate@example.com"
                value={email}
                onChange={(e) => setEmail(e.target.value)}
              />
            </div>
          )}
          <DialogFooter>
            {created ? (
              <>
                {created.inviteUrl ? <CopyLink url={created.inviteUrl} /> : null}
                <Button onClick={() => closeInvite(false)}>Done</Button>
              </>
            ) : (
              <>
                <Button variant="outline" onClick={() => closeInvite(false)}>
                  Cancel
                </Button>
                <Button onClick={() => invite.mutate()} disabled={!email.trim() || invite.isPending}>
                  {invite.isPending ? "Inviting…" : "Send invite"}
                </Button>
              </>
            )}
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!revoking} onOpenChange={(o) => !o && setRevoking(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Revoke invitation</DialogTitle>
            <DialogDescription>
              Revoke the invitation of {revoking?.email}? Its link stops working. You can invite them again.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setRevoking(null)}>
              Cancel
            </Button>
            <Button variant="destructive" onClick={() => revoking && revoke.mutate(revoking.id)} disabled={revoke.isPending}>
              {revoke.isPending ? "Revoking…" : "Revoke invitation"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Invite to the organization with a role: the person joins it and its projects when they accept. */}
      <Dialog open={addOpen} onOpenChange={closeAdd}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Invite to organization</DialogTitle>
            <DialogDescription>
              Invite someone to this organization with a role{addRole === BASIC ? "" : " and the projects you tick"}. They join when they accept,
              signed in with this email address, which their account must have verified. The invite expires in 7 days.
            </DialogDescription>
          </DialogHeader>
          {orgCreated ? (
            <div className="grid gap-3" data-testid="org-invite-link">
              <p className="text-sm">
                The invitation for <span className="font-medium">{orgCreated.email}</span> is made, but no email was
                sent. {NO_MAIL}
              </p>
              <div className="flex items-center gap-2 bg-muted p-2 font-mono text-xs break-all">
                <span className="flex-1">{orgCreated.inviteUrl}</span>
              </div>
            </div>
          ) : (
            <div className="grid gap-4">
              <div>
                <Label className="mb-1.5 block" htmlFor="add-member-email">Email</Label>
                <Input
                  id="add-member-email"
                  type="email"
                  autoComplete="email"
                  placeholder="teammate@example.com"
                  value={addEmail}
                  onChange={(e) => setAddEmail(e.target.value)}
                />
              </div>
              <div>
                <Label className="mb-1.5 block" htmlFor="add-member-role">Role</Label>
                <Select value={addRole} onValueChange={setAddRole}>
                  <SelectTrigger id="add-member-role" className="w-full">
                    <SelectValue placeholder="Pick a role" />
                  </SelectTrigger>
                  <SelectContent>
                    {roleNames.map((r) => (
                      <SelectItem key={r} value={r}>
                        {roleLabel(r)}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                {!addRole && (
                  <p role="status" className="mt-1.5 text-sm text-warning-text">
                    The role {roleLabel(pickedRole)} can no longer be given. Pick another one.
                  </p>
                )}
                {addRole === BASIC && (
                  <p role="status" className="mt-1.5 text-sm text-muted-foreground">
                    {BASIC_HINT} After they have accepted, give it on this page under Access.
                  </p>
                )}
              </div>
              {addRole !== BASIC && <fieldset>
                <legend className="mb-1.5 text-sm font-medium">Projects</legend>
                {orgProjects.map((p) => (
                  <label key={p.id} className="flex items-center gap-2 py-1 text-sm">
                    <Checkbox
                      checked={addProjects.includes(p.id)}
                      onCheckedChange={(on) =>
                        setAddProjects((cur) => (on === true ? [...cur, p.id] : cur.filter((id) => id !== p.id)))
                      }
                    />
                    {p.name}
                  </label>
                ))}
                <p className="mt-1 text-xs text-muted-foreground">
                  {addProjects.length ? "They join the projects ticked." : "No project ticked: they join the organization only."}
                </p>
              </fieldset>}
            </div>
          )}
          <DialogFooter>
            {orgCreated ? (
              <>
                {orgCreated.inviteUrl ? <CopyLink url={orgCreated.inviteUrl} /> : null}
                <Button onClick={() => closeAdd(false)}>Done</Button>
              </>
            ) : (
              <>
                <Button variant="outline" onClick={() => closeAdd(false)}>
                  Cancel
                </Button>
                <Button onClick={() => addMember.mutate()} disabled={!addEmail.trim() || !addRole || addMember.isPending}>
                  {addMember.isPending ? "Inviting…" : "Send invite"}
                </Button>
              </>
            )}
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!orgRevoking} onOpenChange={(o) => !o && setOrgRevoking(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Revoke invitation</DialogTitle>
            <DialogDescription>
              Revoke the organization invitation of {orgRevoking?.email}? Its link stops working. You can invite them
              again.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setOrgRevoking(null)}>
              Cancel
            </Button>
            <Button
              variant="destructive"
              onClick={() => orgRevoking && orgRevoke.mutate(orgRevoking.id)}
              disabled={orgRevoke.isPending}
            >
              {orgRevoke.isPending ? "Revoking…" : "Revoke invitation"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!removing} onOpenChange={(o) => !o && setRemoving(null)}>
        <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto wrap-anywhere">
          <DialogHeader>
            <DialogTitle>Remove member</DialogTitle>
            <DialogDescription>
              Remove {removing?.email ?? removing?.sub} from the organization? They lose access to its projects.
            </DialogDescription>
          </DialogHeader>
          {removing && <MemberTokens projects={managed.filter((p) => org && p.organizationId === org.id)} sub={removing.sub} />}
          <DialogFooter>
            <Button variant="outline" onClick={() => setRemoving(null)}>
              Cancel
            </Button>
            <Button
              variant="destructive"
              onClick={() => removing && remove.mutate(removing.sub)}
              disabled={remove.isPending}
            >
              {remove.isPending ? "Removing…" : "Remove member"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Add an org member to this project. */}
      <Dialog open={pmAddOpen} onOpenChange={setPmAddOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Add to project</DialogTitle>
            <DialogDescription>Give an organization member access to this project.</DialogDescription>
          </DialogHeader>
          <div className="grid gap-4">
            <div>
              <Label className="mb-1.5 block" htmlFor="pm-member">Member</Label>
              {addCandidates.length ? (
                <Select value={pmSub} onValueChange={setPmSub}>
                  <SelectTrigger id="pm-member" className="w-full">
                    <SelectValue placeholder="Pick a member" />
                  </SelectTrigger>
                  <SelectContent>
                    {addCandidates.map((m) => (
                      <SelectItem key={m.sub} value={m.sub}>
                        {m.email ?? m.sub}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              ) : (
                <p className="text-sm text-muted-foreground">
                  Every organization member is already on this project.
                </p>
              )}
            </div>
            <div>
              <Label className="mb-1.5 block" htmlFor="pm-role">Role</Label>
              <Select value={pmRole} onValueChange={setPmRole}>
                <SelectTrigger id="pm-role" className="w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="MEMBER">{roleLabel("MEMBER")}</SelectItem>
                  {mayOwn ? <SelectItem value="OWNER">{roleLabel("OWNER")}</SelectItem> : null}
                </SelectContent>
              </Select>
            </div>
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setPmAddOpen(false)}>
              Cancel
            </Button>
            <Button onClick={() => addProjectMember.mutate()} disabled={!pmSub || addProjectMember.isPending}>
              {addProjectMember.isPending ? "Adding…" : "Add to project"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!pmRemoving} onOpenChange={(o) => !o && setPmRemoving(null)}>
        <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto wrap-anywhere">
          <DialogHeader>
            <DialogTitle>Remove from project</DialogTitle>
            <DialogDescription>
              Remove {pmRemoving?.email ?? pmRemoving?.sub} from this project? They stay in the organization.
            </DialogDescription>
          </DialogHeader>
          {pmRemoving && <MemberTokens projects={managed.filter((p) => p.id === pid)} sub={pmRemoving.sub} />}
          <DialogFooter>
            <Button variant="outline" onClick={() => setPmRemoving(null)}>
              Cancel
            </Button>
            <Button
              variant="destructive"
              onClick={() => pmRemoving && removeProjectMember.mutate(pmRemoving.sub)}
              disabled={removeProjectMember.isPending}
            >
              {removeProjectMember.isPending ? "Removing…" : "Remove from project"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
