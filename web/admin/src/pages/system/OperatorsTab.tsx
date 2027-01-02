import { useMemo, useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { Pencil, UserMinus, UserPlus } from "lucide-react"
import { toast } from "sonner"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { apiFetch } from "@/lib/api"
import { useAdminMe } from "@/lib/auth"
import { useAdminList } from "@/lib/hooks"
import { hasPermission } from "@/lib/permissions"
import { adminRoleLabel } from "@/lib/roles"

// A row of GET /admin/admin-permissions. The id is what the role was granted to: an e-mail address or an account ID.
type Operator = { id: string; email?: string; role?: string; pending?: boolean; operatorSubs?: string[] }

const PATH = "/admin/admin-permissions"

// Who holds which operator role (internal/platform/admin/adminpermission.go). A revoke keeps the row: an account that is
// not in the list holds every permission.
export function OperatorsTab({ roles }: { roles: { name: string; expandedPermissions?: string[] }[] }) {
  const qc = useQueryClient()
  const { data: me } = useAdminMe()
  const { data, isLoading, error } = useAdminList<Operator>(PATH)
  const canManage = hasPermission(me?.permissions, "admin:permission:manage")
  // The API refuses a role that holds more than the caller's own.
  const givable = roles.filter((r) => (r.expandedPermissions ?? []).every((p) => hasPermission(me?.permissions, p)))

  // null = closed; { row: null } = give a role to somebody; { row } = change that person's role.
  const [dialog, setDialog] = useState<{ row: Operator | null } | null>(null)
  const [person, setPerson] = useState("")
  const [role, setRole] = useState("")
  const several = /[\s,;]/.test(person.trim()) // the API refuses it: nobody has such an address or ID
  const [revoking, setRevoking] = useState<Operator | null>(null)

  const save = useMutation({
    mutationFn: () =>
      dialog?.row
        ? apiFetch(`${PATH}/${encodeURIComponent(dialog.row.id)}`, { method: "PUT", body: { role } })
        : apiFetch(PATH, { method: "POST", body: { sub: person.trim(), role } }),
    onSuccess: () => {
      toast.success("Role saved")
      setDialog(null)
      void qc.invalidateQueries({ queryKey: ["admin-list", PATH] })
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const revoke = useMutation({
    mutationFn: (id: string) => apiFetch(`${PATH}/${encodeURIComponent(id)}`, { method: "DELETE" }),
    onSuccess: () => {
      toast.success("Access revoked")
      setRevoking(null)
      void qc.invalidateQueries({ queryKey: ["admin-list", PATH] })
    },
    onError: (e: Error) => toast.error(e.message),
  })

  const sub = me?.sub
  const columns = useMemo<ColumnDef<Operator, any>[]>(
    () => [
      {
        id: "person",
        accessorFn: (o) => o.email || o.id,
        header: sortableHeader("Operator"),
        cell: ({ row, getValue }) => (
          <span className="flex flex-wrap items-center gap-2">
            {getValue()}
            {isSelf(row.original, sub) ? <Badge variant="outline">You</Badge> : null}
            {row.original.pending ? <Badge variant="secondary">Not signed in yet</Badge> : null}
          </span>
        ),
      },
      {
        id: "role",
        accessorFn: (o) => adminRoleLabel(o.role || "SUPER_ADMIN"),
        header: sortableHeader("Role"),
      },
      {
        id: "actions",
        header: () => null,
        enableSorting: false,
        cell: ({ row: { original: o } }) =>
          canManage && !isSelf(o, sub) ? (
            <div className="flex justify-end gap-1">
              <Button
                variant="ghost"
                size="icon-sm"
                aria-label={`Change the role of ${o.email || o.id}`}
                onClick={() => {
                  setRole(o.role && o.role !== "REVOKED" ? o.role : "")
                  setDialog({ row: o })
                }}
              >
                <Pencil className="size-4 text-muted-foreground" />
              </Button>
              {o.role !== "REVOKED" ? (
                <Button variant="ghost" size="icon-sm" aria-label={`Revoke the access of ${o.email || o.id}`} onClick={() => setRevoking(o)}>
                  <UserMinus className="size-4 text-muted-foreground" />
                </Button>
              ) : null}
            </div>
          ) : null,
        meta: { width: "w-24" },
      },
    ],
    [canManage, sub, setDialog, setRevoking, setRole],
  )

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <p className="max-w-3xl text-sm text-muted-foreground">
          Everybody with an account in the operator sign-in server can sign in here. The role in this list says what they may
          do; an account that is not in the list holds every permission. To remove somebody for good, disable their account in
          the sign-in server.
        </p>
        {canManage ? (
          <Button
            size="sm"
            onClick={() => {
              setPerson("")
              setRole("")
              setDialog({ row: null })
            }}
          >
            <UserPlus className="size-4" /> Give a role
          </Button>
        ) : null}
      </div>
      <DataTable
        columns={columns}
        data={data?.data ?? []}
        isLoading={isLoading}
        error={error as Error | null}
        searchPlaceholder="Search operators…"
        getRowId={(o) => o.id}
      />

      <Dialog open={dialog !== null} onOpenChange={(o) => !o && !save.isPending && setDialog(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{dialog?.row ? "Change role" : "Give a role"}</DialogTitle>
            <DialogDescription>
              {dialog?.row
                ? `The new role of ${dialog.row.email || dialog.row.id} applies from their next request.`
                : "The person needs an account in the operator sign-in server. The role applies from their next request."}
            </DialogDescription>
          </DialogHeader>
          <form
            id="operator-form"
            className="grid gap-4"
            onSubmit={(e) => {
              e.preventDefault()
              save.mutate()
            }}
          >
            {dialog?.row ? null : (
              <div className="grid gap-2">
                <Label htmlFor="operator-person">E-mail address or account ID</Label>
                <Input id="operator-person" value={person} onChange={(e) => setPerson(e.target.value)} placeholder="name@example.com" aria-invalid={several} aria-describedby="operator-person-hint" />
                <p id="operator-person-hint" role="status" className={several ? "text-xs text-destructive-text" : "text-xs text-muted-foreground"}>
                  {several ? "Name one person: an address or ID has no spaces, commas or semicolons." : person.trim() && !person.includes("@")
                    ? "Without @, this must be the account ID from the sign-in server, not a username or display name."
                    : "Use the address on the account in the sign-in server. If people can change their own address, use the account ID instead."}
                </p>
              </div>
            )}
            <div className="grid gap-2">
              <Label htmlFor="operator-role">Role</Label>
              <Select value={role} onValueChange={setRole}>
                <SelectTrigger id="operator-role" className="w-full">
                  <SelectValue placeholder="Choose a role" />
                </SelectTrigger>
                <SelectContent>
                  {givable.map((r) => (
                    <SelectItem key={r.name} value={r.name}>{adminRoleLabel(r.name)}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
              <p className="text-xs text-muted-foreground">Only roles that hold no more than your own are offered.</p>
            </div>
          </form>
          <DialogFooter>
            <Button variant="outline" disabled={save.isPending} onClick={() => setDialog(null)}>Cancel</Button>
            <Button type="submit" form="operator-form" disabled={!role || (!dialog?.row && (!person.trim() || several)) || save.isPending}>
              Save role
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <Dialog open={!!revoking} onOpenChange={(o) => !o && !revoke.isPending && setRevoking(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Revoke access</DialogTitle>
            <DialogDescription>
              {revoking?.email || revoking?.id} can do nothing in this console from their next request on. They stay in the list
              with no access. Their account in the sign-in server still exists: disable it there too if they leave. API keys
              they created keep working until you delete them.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" disabled={revoke.isPending} onClick={() => setRevoking(null)}>Cancel</Button>
            <Button variant="destructive" onClick={() => revoking && revoke.mutate(revoking.id)} disabled={revoke.isPending}>
              Revoke access
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}

function isSelf(o: Operator, sub?: string): boolean {
  return !!sub && (o.id === sub || !!o.operatorSubs?.includes(sub))
}
