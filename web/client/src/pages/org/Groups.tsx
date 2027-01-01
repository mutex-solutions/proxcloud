import { useId, useMemo, useState } from "react"
import { useMutation, useQuery, useQueryClient, type UseQueryResult } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { ArrowLeft, Copy, MoreHorizontal, Pencil, Plus, Trash2, Users } from "lucide-react"
import { toast } from "sonner"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { EmptyState } from "@/components/empty-state"
import { PageHeader } from "@/components/layout/PageHeader"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { apiFetch } from "@/lib/api"
import { copy } from "@/lib/copy"
import { fmtDateTime } from "@/lib/format"
import type { AccessGroup, AccessGroupMember, Organization } from "@/lib/types"
import { RemoveDialog } from "./RemoveDialog"
import { usePeople, type AccessLists } from "./useAccessLists"

const groupPath = (orgId: string, id: string) => `/organizations/${orgId}/groups/${encodeURIComponent(id)}`
const BY_ID = "user:" // the choice to type an ID, as in the form that gives access
const count = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`

// group: the one to change, none for a new one. provider: the organization has set up an identity provider. One that goes
// while the form is open is the API's to refuse, and a mapping that is there can always be ended.
function GroupDialog({ orgId, provider, group, close, saved }: {
  orgId: string; provider: boolean; group?: AccessGroup; close: () => void; saved: () => void
}) {
  const id = useId()
  const [name, setName] = useState(group?.name ?? "")
  const [idpGroup, setIdpGroup] = useState(group?.idpGroup ?? "")
  // Only what changed is sent: naming the provider's group again would empty the group.
  const renamed = name.trim() !== (group?.name ?? "")
  const mapped = idpGroup.trim() !== (group?.idpGroup ?? "")
  const save = useMutation({
    mutationFn: () => apiFetch(group ? groupPath(orgId, group.id) : `/organizations/${orgId}/groups`, {
      method: group ? "PATCH" : "POST",
      body: { ...(renamed && { name: name.trim() }), ...(mapped && { idpGroup: idpGroup.trim() }) },
    }),
    onSuccess: () => {
      toast.success(group ? "Group changed" : "Group created")
      saved()
      close()
    },
  })
  const ready = name.trim() && (renamed || mapped) && !save.isPending
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && close()}>
      <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{group ? "Change group" : "New group"}</DialogTitle>
          <DialogDescription>Access given to a group reaches everybody in it. A group holds no access until you give it some.</DialogDescription>
        </DialogHeader>
        <form className="grid gap-4" onSubmit={(e) => { e.preventDefault(); if (ready) save.mutate() }}>
          <div className="grid gap-2">
            <Label htmlFor={`${id}-name`}>Name</Label>
            <Input id={`${id}-name`} required maxLength={255} disabled={save.isPending} value={name} onChange={(e) => setName(e.target.value)} placeholder="Operations" />
          </div>
          {(provider || group?.idpGroup || idpGroup) && <div className="grid gap-2">
            <Label htmlFor={`${id}-idp`}>Filled by the provider group</Label>
            <Input id={`${id}-idp`} maxLength={256} disabled={save.isPending} value={idpGroup} onChange={(e) => setIdpGroup(e.target.value)} aria-describedby={`${id}-idp-hint`} />
            <p id={`${id}-idp-hint`} className="text-sm text-muted-foreground">
              Leave it empty to add people yourself. Or enter the exact name of a group at your organization's identity provider:
              its people then join at their next sign-in, and nobody is added by hand.
            </p>
            {group && mapped && <p role="status" className="text-sm text-warning-text">Saving this takes everybody out of the group first.</p>}
          </div>}
          {save.error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">{save.error.message}</p>}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={save.isPending} onClick={close}>Cancel</Button>
            <Button type="submit" disabled={!ready}>{save.isPending ? "Saving…" : group ? "Save" : "Create group"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function GroupPeople({ orgId, group, on, from, back, changed }: {
  orgId: string; group: AccessGroup; on: boolean; from: ReturnType<typeof usePeople>; back: () => void; changed: () => void
}) {
  const { creators, members } = from
  const id = useId()
  const path = `${groupPath(orgId, group.id)}/members`
  const filled = !!group.idpGroup
  const list = useQuery({
    queryKey: ["access-group-members", orgId, group.id, group.idpGroup],
    queryFn: () => apiFetch<AccessGroupMember[]>(path),
    retry: false, gcTime: 0,
  })
  const [picked, setPicked] = useState("")
  const [typed, setTyped] = useState("")
  // Without the right to read the organization its people are not listed: they are named by their ID.
  const adding = picked === BY_ID ? typed.trim() : picked
  const [target, setTarget] = useState<AccessGroupMember | null>(null)
  const refresh = () => {
    void list.refetch()
    changed()
  }
  const add = useMutation({
    mutationFn: () => apiFetch(path, { method: "POST", body: { sub: adding } }),
    onSuccess: () => {
      setPicked("")
      setTyped("")
      toast.success("Person added")
      refresh()
    },
  })
  const remove = useMutation({
    mutationFn: (m: AccessGroupMember) => apiFetch(`${path}/${encodeURIComponent(m.sub)}`, { method: "DELETE" }),
    onSuccess: () => {
      setTarget(null)
      toast.success("Person removed from the group")
      refresh()
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const candidates = from.people.filter(([sub]) => !list.data?.some((m) => m.sub === sub))
  const columns = useMemo<ColumnDef<AccessGroupMember>[]>(() => [
    { id: "name", accessorFn: (m) => m.name || m.email, header: sortableHeader("Name"), cell: ({ getValue }) => <span className="font-medium wrap-anywhere">{getValue<string>()}</span> },
    { accessorKey: "email", header: sortableHeader("Email"), cell: ({ getValue }) => <span className="wrap-anywhere">{getValue<string>() || "—"}</span> },
    ...(filled ? [{ accessorKey: "signedInAt", header: sortableHeader("Last sign-in"), cell: ({ row: { original: m } }) => (
      <>{fmtDateTime(m.signedInAt)}{m.lapsed && <span className="block text-warning-text">Lapsed</span>}</>
    ) } satisfies ColumnDef<AccessGroupMember>] : [
      { accessorKey: "addedBy", header: "Added by", cell: ({ row }) => <span className="wrap-anywhere">{creators.get(row.original.addedBy) ?? row.original.addedBy}</span> } satisfies ColumnDef<AccessGroupMember>,
      { id: "actions", header: () => null, meta: { width: "w-28" }, cell: ({ row: { original: m } }) => (
        <Button size="sm" variant="ghost" aria-label={`Remove ${m.email || m.name} from the group`} onClick={() => setTarget(m)}><Trash2 aria-hidden="true" /> Remove</Button>
      ) } satisfies ColumnDef<AccessGroupMember>,
    ]),
  ], [creators, filled])

  return (
    <>
      <Button size="sm" variant="outline" className="mb-4" onClick={back}><ArrowLeft aria-hidden="true" /> All groups</Button>
      <PageHeader title={group.name} eyebrow="Group"
        description={filled ? `Filled by the provider group ${group.idpGroup}. Change who is in it at your identity provider.` : "Everybody here has the access given to the group."} />
      {filled && <p className="mb-4 text-sm text-muted-foreground">
        People join at their sign-in and count for 7 days after it. “Lapsed” is normal: they have the group’s access again when they
        sign in and the provider still names them.
      </p>}
      {on && !filled && (
        <form className="mb-4 grid max-w-xl gap-2" onSubmit={(e) => { e.preventDefault(); if (adding && !add.isPending) add.mutate() }}>
          <Label htmlFor={id}>Add a person</Label>
          <div className="flex flex-wrap items-center gap-2">
            <Select value={picked} onValueChange={setPicked} disabled={add.isPending || !(candidates.length || from.hidden)}>
              <SelectTrigger id={id} className="min-w-0 flex-1"><SelectValue placeholder={candidates.length || from.hidden ? "Pick a member" : members.isSuccess ? "Nobody left to add" : ""} /></SelectTrigger>
              <SelectContent>
                {candidates.map(([sub, label]) => <SelectItem key={sub} value={sub}>{label}</SelectItem>)}
                {from.hidden && <SelectItem value={BY_ID}>Somebody else, by user ID</SelectItem>}
              </SelectContent>
            </Select>
            <Button type="submit" disabled={!adding || add.isPending}>{add.isPending ? "Adding…" : "Add to group"}</Button>
          </div>
          {picked === BY_ID && (
            <div className="grid gap-2">
              <Label htmlFor={`${id}-sub`}>User ID</Label>
              <Input id={`${id}-sub`} required maxLength={255} autoComplete="off" disabled={add.isPending} value={typed} onChange={(e) => setTyped(e.target.value)} aria-describedby={`${id}-sub-hint`} />
              <p id={`${id}-sub-hint`} className="text-sm text-muted-foreground">Your role does not show you everybody in the organization. Each person finds their user ID on their account page.</p>
            </div>
          )}
          {members.error && !from.hidden && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">
            Could not load everybody to pick from: {members.error.message} <Button type="button" variant="outline" size="sm" onClick={() => void members.refetch()}>Retry</Button>
          </p>}
          {add.error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">{add.error.message}</p>}
        </form>
      )}
      <div aria-live="polite">
        {list.isPending && <p role="status">Loading people…</p>}
        {list.error && <p role="alert" className="mb-4 text-sm text-destructive-text wrap-anywhere">
          Could not load the people of this group: {list.error.message} <Button variant="outline" size="sm" onClick={() => void list.refetch()}>Retry</Button>
        </p>}
        {list.data && (list.data.length ? <DataTable columns={columns} data={list.data} getRowId={(m) => m.sub} /> : <EmptyState icon={Users} title="Nobody in this group" />)}
      </div>
      {target && (
        <RemoveDialog title="Remove from group?" action="Remove" pending={remove.isPending} close={() => setTarget(null)} onConfirm={() => remove.mutate(target)}>
          {target.name || target.email} loses the access of the group {group.name} with the next request. They stay in the organization.
        </RemoveDialog>
      )}
    </>
  )
}

// Without the right to manage the organization's members only names and counts are shown. pid: the project the page is in, if any.
export function Groups({ pid, org, lists, groups }: {
  pid: string; org: Organization; lists: AccessLists; groups: UseQueryResult<AccessGroup[]>
}) {
  const { on, managesOrg: manage } = lists
  const orgId = org.id
  const from = usePeople(pid, orgId, lists.managesProject)
  const qc = useQueryClient()
  const [openId, setOpenId] = useState("")
  const [form, setForm] = useState<{ group?: AccessGroup } | null>(null)
  const [target, setTarget] = useState<AccessGroup | null>(null)
  const refresh = () => void groups.refetch()
  const remove = useMutation({
    mutationFn: (g: AccessGroup) => apiFetch(groupPath(orgId, g.id), { method: "DELETE" }),
    onSuccess: () => {
      setTarget(null)
      toast.success("Group deleted")
      refresh()
      void qc.invalidateQueries({ queryKey: ["access-grants"] })
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const columns = useMemo<ColumnDef<AccessGroup>[]>(() => [
    { accessorKey: "name", header: sortableHeader("Name"), cell: ({ row: { original: g } }) => (
      <>
        <span className="font-medium wrap-anywhere">{g.name}</span>
        {g.idpGroup && <span className="block text-xs text-muted-foreground wrap-anywhere">Filled by the provider group {g.idpGroup}</span>}
      </>
    ) },
    { accessorKey: "memberCount", header: sortableHeader("People") },
    { accessorKey: "grantCount", header: sortableHeader("Access given") },
    ...(manage ? [{ id: "actions", header: () => null, meta: { width: "w-36" }, cell: ({ row: { original: g } }) => (
      <div className="flex items-center justify-end">
        <Button size="sm" variant="ghost" aria-label={`People in ${g.name}`} onClick={() => setOpenId(g.id)}><Users aria-hidden="true" /> People</Button>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="ghost" size="icon-sm" aria-label={`Actions for the group ${g.name}`}><MoreHorizontal aria-hidden="true" /></Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end">
            {on && <DropdownMenuItem onClick={() => setForm({ group: g })}><Pencil aria-hidden="true" /> Change</DropdownMenuItem>}
            <DropdownMenuItem onClick={() => void copy("Group ID", g.id)}><Copy aria-hidden="true" /> Copy group ID</DropdownMenuItem>
            <DropdownMenuItem variant="destructive" onClick={() => setTarget(g)}><Trash2 aria-hidden="true" /> Delete</DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    ) } satisfies ColumnDef<AccessGroup>] : []),
  ], [manage, on])

  const open = manage && groups.data?.find((g) => g.id === openId)
  if (open) return <GroupPeople key={open.id} orgId={orgId} group={open} on={on} from={from} back={() => setOpenId("")} changed={refresh} />
  return (
    <>
      <PageHeader title="Groups" eyebrow="Organization"
        description="Put people in a group and give the group access. Whoever joins has it at once, whoever leaves loses it."
        actions={on && manage && <Button size="sm" onClick={() => setForm({})}><Plus aria-hidden="true" /> New group</Button>}
      />
      {!on && <p role="status" className="mb-4 text-sm text-warning-text">The operator has switched off new access. You can still remove people and delete groups.</p>}
      <div aria-live="polite">
        {groups.error && <p role="alert" className="mb-4 text-sm text-destructive-text wrap-anywhere">
          Could not load the groups: {groups.error.message} <Button variant="outline" size="sm" onClick={refresh}>Retry</Button>
        </p>}
        {groups.data && (groups.data.length ? <DataTable columns={columns} data={groups.data} /> : <EmptyState icon={Users} title="No groups" />)}
      </div>
      {form && <GroupDialog orgId={orgId} provider={!!org.ssoConfigured} group={form.group} close={() => setForm(null)} saved={refresh} />}
      {target && (
        <RemoveDialog title="Delete group?" action="Delete group" pending={remove.isPending} close={() => setTarget(null)} onConfirm={() => remove.mutate(target)}>
          {`“${target.name}” goes with ${count(target.grantCount, "access grant", "access grants")}. ${count(target.memberCount, "person loses", "people lose")} what it gave them. They stay in the organization.`}
        </RemoveDialog>
      )}
    </>
  )
}
