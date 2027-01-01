import { useId, useMemo, useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { KeyRound, Pencil, Plus, Trash2 } from "lucide-react"
import { toast } from "sonner"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { EmptyState } from "@/components/empty-state"
import { PageHeader } from "@/components/layout/PageHeader"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  Select, SelectContent, SelectGroup, SelectItem, SelectLabel, SelectTrigger, SelectValue,
} from "@/components/ui/select"
import { accessLevels, apiFetch, refused } from "@/lib/api"
import { fmtDateTime } from "@/lib/format"
import { useCloudList } from "@/lib/hooks"
import type { AccessGrant } from "@/lib/types"
import { LevelPicker, type Level } from "./AccessTokens"
import { endTime, type End, type Rights } from "./access"
import { EndPicker } from "./EndPicker"
import { RemoveDialog } from "./RemoveDialog"
import { usePeople, type AccessLists } from "./useAccessLists"
import { holds } from "./useOrg"

const LEVELS: Level[] = [
  [accessLevels.read, "can view cloud resources but cannot get credentials or run actions.", "read"],
  [accessLevels.manage, "can also create, change and delete resources and get cluster logins, but not S3 keys.", "manage"],
  [accessLevels.full, "can also read S3 keys, but cannot manage members, settings or billing.", "full"],
]
const SERVER_LEVELS: Level[] = [
  [accessLevels.read, "can see this server and nothing else of the project.", "read"],
  [accessLevels.operate, "can also start, stop and restart it.", "operate"],
]
const GOES_ON = "S3 keys, cluster logins and passwords the person has seen go on working after this date."

const nameOf = (g: AccessGrant) => g.principal.name || g.principal.email || g.principal.id

type Scope = "project" | "organization"
type Place = Scope | "server"
const placeOf = (g: AccessGrant): Place => g.resourceId ? "server" : g.projectId ? "project" : "organization"

// Nobody gives what they do not hold through their own role (MayGive in the project and organization policies, which
// decide). Operator takes the right to change resources.
const LEVEL_KEYS: Record<AccessGrant["level"], string[]> = {
  read: ["read"], manage: ["read", "manage"], full: ["read", "manage", "api_access"], operate: ["read", "manage"],
}
const levelsAt = (place: Place, rights: Rights) => (place === "server" ? SERVER_LEVELS : LEVELS).filter(([, , level]) =>
  LEVEL_KEYS[level as AccessGrant["level"]].every((key) => holds(rights[place === "organization" ? place : "project"], `project:cloud_resource:${key}`)))

const grantsPath = (where: Scope, pid: string, orgId: string) => where === "organization" ? `/organizations/${orgId}/grants` : `/project/${pid}/grants`

function ServerSelect({ pid, value, onChange, disabled }: { pid: string; value: string; onChange: (id: string) => void; disabled: boolean }) {
  const id = useId()
  const { data, isPending, error } = useCloudList(pid, "SERVER", "", false, "all")
  // The VM of a load balancer and the nodes of a cluster belong to those, and are not shared one by one.
  const servers = data?.filter((r) => !r.data?.server?.loadBalancerId && !r.data?.server?.k8sCluster)
  return (
    <div className="grid gap-2">
      <Label htmlFor={id}>Server</Label>
      <Select value={value} onValueChange={onChange} disabled={disabled || !servers?.length}>
        <SelectTrigger id={id} className="w-full"><SelectValue placeholder={isPending ? "Loading servers…" : "Pick a server"} /></SelectTrigger>
        <SelectContent>{servers?.map((r) => <SelectItem key={r.id} value={r.id}>{r.name || r.id}</SelectItem>)}</SelectContent>
      </Select>
      {error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">Could not load the servers: {error.message}</p>}
      {servers?.length === 0 && <p className="text-sm text-muted-foreground">This project has no servers.</p>}
    </div>
  )
}

// Gives access, or changes the level and the end of a grant: the API has one request for both.
function GrantDialog({ row, pid, orgId, places, lists, from, close, saved }: {
  row?: AccessGrant; pid: string; orgId: string; places: Place[]; lists: AccessLists; from: ReturnType<typeof usePeople>
  close: () => void; saved: (where: Scope) => void
}) {
  const { rights, groupList, groupsHidden } = lists
  const { people, members } = from
  const groups = groupList.data ?? []
  const id = useId()
  const [who, setWho] = useState(row ? `${row.principal.type}:${row.principal.id}` : "")
  const [otherId, setOtherId] = useState("")
  const [where, setWhere] = useState<Place>(row ? placeOf(row) : places[0])
  const [server, setServer] = useState(row?.resourceId ?? "")
  const [level, setLevel] = useState<string>(row?.level ?? "read")
  const running = row?.expiresAt && !row.expired ? row.expiresAt : undefined
  // Access that has ended starts again only with an end somebody chose.
  const [end, setEnd] = useState<End>({ choice: running ? "keep" : row?.expiresAt ? "" : row ? "none" : "30", date: "" })
  const levels = levelsAt(where, rights)
  // Without the right to read the organization there is no list of its people or groups: they are named by their ID.
  const byId = who === "user:" ? "User ID" : who === "group:" ? "Group ID" : ""
  const sources = [members, groupList]
  const unread = sources.filter((s) => s.error && !refused(s.error))
  const loading = sources.some((s) => s.isLoading)
  const scope = where === "organization" ? "organization" : "project"
  const save = useMutation({
    mutationFn: () => {
      const [type, ...principal] = (byId ? who + otherId.trim() : who).split(":")
      return apiFetch(grantsPath(scope, pid, orgId), { method: "POST", body: {
        principal: { type, id: principal.join(":") }, level, ...(where === "server" && { resourceId: server }),
        expiresAt: end.choice === "keep" ? running : endTime(end),
      } })
    },
    onSuccess: () => {
      toast.success(row ? "Access changed" : "Access given")
      saved(scope)
      close()
    },
  })
  const ready = who && (!byId || otherId.trim()) && end.choice && levels.some(([, , value]) => value === level) && (where !== "server" || server) && !save.isPending
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && close()}>
      <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{row ? "Change access" : "Give access"}</DialogTitle>
          <DialogDescription className="wrap-anywhere">
            {row ? `${nameOf(row)}: choose another level or end.` :
              "Access lets somebody work with cloud resources. It never lets them manage members, settings or billing. Giving it again at the same place replaces the level and the end."}
          </DialogDescription>
        </DialogHeader>
        <form className="grid grid-cols-1 gap-4" onSubmit={(e) => { e.preventDefault(); if (ready) save.mutate() }}>
          {!row && (
            <>
              <div className="grid gap-2">
                <Label htmlFor={`${id}-who`}>Person or group</Label>
                {people.length || groups.length || from.hidden || groupsHidden ? (
                  <Select value={who} onValueChange={(v) => { setWho(v); setOtherId("") }} disabled={save.isPending}>
                    <SelectTrigger id={`${id}-who`} className="w-full"><SelectValue placeholder="Pick a person or a group" /></SelectTrigger>
                    <SelectContent>
                      {people.length > 0 && <SelectGroup>
                        <SelectLabel>People</SelectLabel>
                        {people.map(([sub, label]) => <SelectItem key={sub} value={`user:${sub}`}>{label}</SelectItem>)}
                      </SelectGroup>}
                      {groups.length > 0 && <SelectGroup>
                        <SelectLabel>Groups</SelectLabel>
                        {groups.map((g) => <SelectItem key={g.id} value={`group:${g.id}`}>{g.name}</SelectItem>)}
                      </SelectGroup>}
                      {from.hidden && <SelectItem value="user:">Somebody else, by user ID</SelectItem>}
                      {groupsHidden && <SelectItem value="group:">A group, by its ID</SelectItem>}
                    </SelectContent>
                  </Select>
                ) : !unread.length && <p className="text-sm text-muted-foreground">
                  {loading ? "Loading people and groups…" : "Nobody else is in the organization, and it has no groups. Invite somebody first."}
                </p>}
                {from.hidden && <p className="text-sm text-muted-foreground">
                  Your role does not show you everybody in the organization, only the people of this project. Anybody else in it can tell you their user ID from their account page.
                </p>}
                {groupsHidden && <p className="text-sm text-muted-foreground">
                  Your role does not show you the groups of the organization. Somebody who manages them can copy the ID of one from the list of groups.
                </p>}
                {unread.map((s, i) => <p key={i} role="alert" className="text-sm text-destructive-text wrap-anywhere">
                  Could not load everybody to pick from: {s.error?.message} <Button type="button" variant="outline" size="sm" onClick={() => void s.refetch()}>Retry</Button>
                </p>)}
              </div>
              {byId && (
                <div className="grid gap-2">
                  <Label htmlFor={`${id}-other`}>{byId}</Label>
                  <Input id={`${id}-other`} required maxLength={255} autoComplete="off" disabled={save.isPending} value={otherId} onChange={(e) => setOtherId(e.target.value)} />
                </div>
              )}
              <div className="grid gap-2">
                <Label htmlFor={`${id}-where`}>Where</Label>
                <Select value={where} disabled={save.isPending} onValueChange={(v) => { setWhere(v as Place); setLevel("read") }}>
                  <SelectTrigger id={`${id}-where`} className="w-full"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    {places.includes("project") && <SelectItem value="project">This project</SelectItem>}
                    {places.includes("server") && <SelectItem value="server">One server of this project</SelectItem>}
                    {places.includes("organization") && <SelectItem value="organization">Whole organization</SelectItem>}
                  </SelectContent>
                </Select>
              </div>
              {where === "server" && <ServerSelect pid={pid} value={server} onChange={setServer} disabled={save.isPending} />}
            </>
          )}
          {where === "organization" && <p className="text-sm text-muted-foreground">This includes projects created later.</p>}
          <LevelPicker level={level} onChange={setLevel} disabled={save.isPending} levels={levels} />
          <div className="grid gap-2">
            <EndPicker label="Ends" dateLabel="End date (end of day UTC)" end={end} onChange={setEnd} disabled={save.isPending}
              choices={[...(running ? [["keep", `As now: ${fmtDateTime(running)}`] as [string, string]] : []),
                ["none", "No end"], ["1", "In 1 day"], ["7", "In 7 days"], ["30", "In 30 days"]]} />
            <p className="text-sm text-warning-text">{GOES_ON}</p>
          </div>
          {save.error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">{save.error.message}</p>}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={save.isPending} onClick={close}>Cancel</Button>
            <Button type="submit" disabled={!ready}>{save.isPending ? "Saving…" : row ? "Save" : "Give access"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

// pid "": the organization alone.
export function AccessGrants({ pid, orgId, lists }: { pid: string; orgId: string; lists: AccessLists }) {
  const { on, rights, project, organization } = lists
  const from = usePeople(pid, orgId, lists.managesProject)
  const { creators } = from
  const id = useId()
  const qc = useQueryClient()
  const [choice, setChoice] = useState<Scope>("project")
  const scopes: Scope[] = [...(project ? ["project" as const] : []), ...(organization ? ["organization" as const] : [])]
  const scope = scopes.includes(choice) ? choice : scopes[0]
  const list = scope === "organization" ? organization : project
  const places = (["project", "server", "organization"] as const).filter((p) => scopes.includes(p === "server" ? "project" : p) && levelsAt(p, rights).length > 0)
  const [form, setForm] = useState<{ row?: AccessGrant } | null>(null)
  const [target, setTarget] = useState<AccessGrant | null>(null)
  const refresh = () => {
    void qc.invalidateQueries({ queryKey: ["access-grants"] })
    void qc.invalidateQueries({ queryKey: ["access-groups"] }) // they count their grants
  }
  const remove = useMutation({
    mutationFn: (g: AccessGrant) => apiFetch(`${grantsPath(g.projectId ? "project" : "organization", pid, orgId)}/${encodeURIComponent(g.id)}`, { method: "DELETE" }),
    onSuccess: () => {
      setTarget(null)
      toast.success("Access removed")
      refresh()
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const columns = useMemo<ColumnDef<AccessGrant>[]>(() => [
    { id: "who", accessorFn: nameOf, header: sortableHeader("Who"), cell: ({ row: { original: g } }) => (
      <>
        <span className="font-medium wrap-anywhere">{nameOf(g)}</span>
        <span className="block text-xs text-muted-foreground wrap-anywhere">
          {g.principal.type === "group" ? "Group" : g.principal.email !== nameOf(g) && g.principal.email}
        </span>
      </>
    ) },
    { id: "level", accessorFn: (g) => accessLevels[g.level] ?? g.level, header: sortableHeader("Level") },
    { id: "where", accessorFn: (g) => g.resourceId ? g.resourceName || g.resourceId : g.projectId ? "This project" : "Whole organization", header: sortableHeader("Where"),
      cell: ({ getValue, row: { original: g } }) => (
        <span className="wrap-anywhere">{g.resourceId && "Server "}{getValue<string>()} {g.inherited && <Badge variant="outline">Inherited</Badge>}</span>
      ) },
    { accessorKey: "expiresAt", header: sortableHeader("Until"), cell: ({ row: { original: g } }) => !g.expiresAt ? "No end" : (
      <>{g.expired && <span className="block text-destructive-text">Ended</span>}{fmtDateTime(g.expiresAt)}</>
    ) },
    { accessorKey: "madeBy", header: "Given by", cell: ({ row }) => (
      <span className="wrap-anywhere">{creators.get(row.original.madeBy) ?? row.original.madeBy}</span>
    ) },
    { id: "actions", header: () => null, meta: { width: "w-52" }, cell: ({ row: { original: g } }) => g.inherited ? (
      <Button size="sm" variant="link" aria-label={`Open organization list for ${nameOf(g)}`} onClick={() => setChoice("organization")}>
        Open organization list
      </Button>
    ) : (
      <div className="flex items-center justify-end">
        {on && levelsAt(placeOf(g), rights).length > 0 && <Button size="sm" variant="ghost" aria-label={`Change the access of ${nameOf(g)}`} onClick={() => setForm({ row: g })}><Pencil aria-hidden="true" /> Change</Button>}
        <Button size="sm" variant="ghost" aria-label={`Remove the access of ${nameOf(g)}`} onClick={() => setTarget(g)}><Trash2 aria-hidden="true" /> Remove</Button>
      </div>
    ) },
  ], [creators, on, rights])

  return (
    <>
      <PageHeader title="Access" eyebrow={scope === "organization" ? "Organization" : "Project"}
        description="What a person or a group may do with cloud resources beside their role, and until when."
        actions={on && places.length > 0 && <Button size="sm" onClick={() => setForm({})}><Plus aria-hidden="true" /> Give access</Button>}
      />
      {!on && <p role="status" className="mb-4 text-sm text-warning-text">The operator has switched off new access. You can still remove access given before.</p>}
      {on && !places.length && <p className="mb-4 text-sm text-muted-foreground">You can remove access here. {project
        ? "To give it, you need at least the right to view cloud resources through your own role."
        : "Only an owner or admin of the organization gives access to all of it."}</p>}
      {scopes.length > 1 && (
        <div className="mb-4 flex flex-wrap items-center gap-2">
          <Label htmlFor={id}>Show access to</Label>
          <Select value={scope} onValueChange={(v) => setChoice(v as Scope)}>
            <SelectTrigger id={id} size="sm" className="w-52"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectItem value="project">This project</SelectItem>
              <SelectItem value="organization">Whole organization</SelectItem>
            </SelectContent>
          </Select>
        </div>
      )}
      <div aria-live="polite">
        {list?.error && <p role="alert" className="mb-4 text-sm text-destructive-text wrap-anywhere">
          Could not load the access list: {list.error.message} <Button variant="outline" size="sm" onClick={() => void list.refetch()}>Retry</Button>
        </p>}
        {list?.data && (list.data.length ? <DataTable key={scope} columns={columns} data={list.data} /> :
          <EmptyState icon={KeyRound} title="No access given" hint={scope === "organization" ? "Access to the whole organization is listed here." : "Members with a role that opens this project are on the Members tab."} />)}
      </div>
      {form && (
        <GrantDialog row={form.row} pid={pid} orgId={orgId} places={places} lists={lists} from={from} close={() => setForm(null)}
          saved={(where) => { setChoice(where); refresh() }} />
      )}
      {target && (
        <RemoveDialog title="Remove access?" action="Remove access" pending={remove.isPending} close={() => setTarget(null)} onConfirm={() => remove.mutate(target)}>
          {nameOf(target)} loses the level {accessLevels[target.level] ?? target.level} here with the next request. Their role stays as it is.
          Rotate S3 keys, cluster logins and passwords they have seen separately.
        </RemoveDialog>
      )}
    </>
  )
}
