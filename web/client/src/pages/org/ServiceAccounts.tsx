import { useId, useMemo, useState } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQueries } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { ArrowLeft, KeyRound, MoreHorizontal, Plus, Trash2 } from "lucide-react"
import { toast } from "sonner"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { PageHeader } from "@/components/layout/PageHeader"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ApiError, apiFetch } from "@/lib/api"
import type { Project } from "@/lib/types"
import { LevelPicker, type ServiceAccount } from "./AccessTokens"
import { AccountDetails } from "./Workloads"

const accountLink = (pid: string, id: string) => `/p/${pid}/org/members?serviceAccount=${encodeURIComponent(id)}`

// A person can issue tokens and add workloads for an account somebody else created. Check who did that, not the account creator.
export function MemberTokens({ projects, sub }: { projects: Project[]; sub: string }) {
  const checks = useQueries({ queries: projects.map(({ id }) => ({
    queryKey: ["service-account-issuer", id, sub],
    queryFn: () => apiFetch<ServiceAccount[]>(`/project/${id}/service-accounts?tokenMadeBy=${encodeURIComponent(sub)}`),
    retry: false, gcTime: 0,
  })) })
  // An account that is off keeps its workloads, and they work again once it is on. Only after a move to another organization does switching on drop them.
  const links = checks.flatMap((check, i) => check.isError ? [] : (check.data ?? []).filter((a) => a.disabledReason !== "project_moved").map((a) => (
    <li key={a.id}>
      <Link className="text-primary-text underline" to={accountLink(projects[i].id, a.id)}>{projects[i].name}: {a.name}</Link>
      {a.disabled && " (off; its workloads work again when it is switched on)"}
    </li>
  )))
  return (
    <div className="grid gap-2 text-sm wrap-anywhere empty:hidden" aria-live="polite">
      {checks.some((q) => q.isPending) && <p>Checking service accounts…</p>}
      {checks.map(({ error }, i) => error && !(error instanceof ApiError && error.status === 404) && (
        <p key={projects[i].id} role="alert" className="text-destructive-text">Could not check service accounts in {projects[i].name}: {error.message}</p>
      ))}
      {links.length > 0 && <>
        <p>This member has seen tokens of these service accounts or added workloads to them. Removing the member leaves both in place. Replace or revoke the tokens, and check the workloads:</p>
        <ul>{links}</ul>
      </>}
    </div>
  )
}

function NewAccount({ pid, close, refresh }: { pid: string; close: () => void; refresh: () => void }) {
  const id = useId()
  const [name, setName] = useState("")
  const [level, setLevel] = useState("read")
  const create = useMutation({
    mutationFn: () => apiFetch(`/project/${pid}/service-accounts`, { method: "POST", body: { name: name.trim(), level } }),
    onSuccess: () => {
      close()
      refresh()
      toast.success("Service account created")
    },
  })
  return (
    <Dialog open onOpenChange={(open) => !open && !create.isPending && close()}>
      <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto">
        <DialogHeader>
          <DialogTitle>New service account</DialogTitle>
          <DialogDescription>Choose a level you hold. The account keeps working when you leave. Create its tokens separately.</DialogDescription>
        </DialogHeader>
        <form className="grid gap-4" onSubmit={(e) => { e.preventDefault(); if (name.trim() && !create.isPending) create.mutate() }}>
          <div className="grid gap-2">
            <Label htmlFor={id}>Name</Label>
            <Input id={id} required maxLength={100} disabled={create.isPending} value={name} onChange={(e) => setName(e.target.value)} placeholder="Deployer" />
          </div>
          <LevelPicker level={level} onChange={setLevel} disabled={create.isPending} />
          {create.error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">{create.error.message}</p>}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={create.isPending} onClick={close}>Cancel</Button>
            <Button type="submit" disabled={create.isPending || !name.trim()}>{create.isPending ? "Creating…" : "Create account"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

type Change = { account: ServiceAccount; action: "Switch off" | "Switch on" | "Delete" }

export function ServiceAccounts({ pid, accounts, creators, refresh, accountId, back }: {
  pid: string; accounts: ServiceAccount[]; creators: Map<string, string>; refresh: () => void; accountId: string | null; back: () => void
}) {
  const [creating, setCreating] = useState(false)
  const [target, setTarget] = useState<Change | null>(null)
  const change = useMutation({
    mutationFn: ({ account, action }: Change) => apiFetch(`/project/${pid}/service-accounts/${encodeURIComponent(account.id)}`,
      action === "Delete" ? { method: "DELETE" } : { method: "PATCH", body: { disabled: action === "Switch off" } }),
    onSuccess: (_, { action }) => {
      setTarget(null)
      refresh()
      toast.success(action === "Delete" ? "Service account deleted" : "Service account updated")
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const columns = useMemo<ColumnDef<ServiceAccount>[]>(() => [
    { accessorKey: "name", header: sortableHeader("Name"), cell: ({ row }) => <span className="font-medium wrap-anywhere">{row.original.name}</span> },
    { accessorKey: "level", header: sortableHeader("Level") },
    { accessorKey: "madeBy", header: "Created by", cell: ({ row }) => (
      <span className="wrap-anywhere">{creators.get(row.original.madeBy) ?? row.original.madeBy}</span>
    ) },
    { accessorKey: "disabled", header: "State", cell: ({ row: { original: a } }) => !a.disabled ? "On" : (
      <span className="text-warning-text wrap-anywhere">Off{a.disabledReason && `: ${a.disabledReason === "project_moved" ? "project moved to another organization" : a.disabledReason}`}</span>
    ) },
    { id: "actions", header: () => null, meta: { width: "w-36" }, cell: ({ row: { original: a } }) => (
      <div className="flex items-center justify-end">
        <Button asChild size="sm" variant="ghost">
          <Link to={accountLink(pid, a.id)} aria-label={`Tokens for ${a.name}`}><KeyRound aria-hidden="true" /> Tokens</Link>
        </Button>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button variant="ghost" size="icon-sm" aria-label={`Actions for ${a.name}`}><MoreHorizontal aria-hidden="true" /></Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent align="end">
            <DropdownMenuItem onClick={() => setTarget({ account: a, action: a.disabled ? "Switch on" : "Switch off" })}>
              {a.disabled ? "Switch on" : "Switch off"}
            </DropdownMenuItem>
            <DropdownMenuItem variant="destructive" onClick={() => setTarget({ account: a, action: "Delete" })}>
              <Trash2 aria-hidden="true" /> Delete
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
    ) },
  ], [creators, pid])

  if (accountId) {
    const account = accounts.find((a) => a.id === accountId)
    return (
      <>
        <Button size="sm" variant="outline" className="mb-4" onClick={back}><ArrowLeft aria-hidden="true" /> All service accounts</Button>
        {account ? <AccountDetails key={account.id} pid={pid} account={account} creators={creators} /> :
          <p role="alert" className="text-sm text-destructive-text">Service account not found.</p>}
      </>
    )
  }
  return (
    <>
      <PageHeader title="Service accounts" eyebrow="Project"
        description="A service account keeps working when its creator leaves. Organization sign-in rules do not apply to it. Switching it off revokes all its tokens immediately."
        actions={<Button size="sm" onClick={() => setCreating(true)}><Plus aria-hidden="true" /> New service account</Button>}
      />
      <DataTable columns={columns} data={accounts} empty="No service accounts" />
      {creating && <NewAccount pid={pid} close={() => setCreating(false)} refresh={refresh} />}
      <Dialog open={!!target} onOpenChange={(open) => !open && !change.isPending && setTarget(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{target?.action} service account?</DialogTitle>
            <DialogDescription className="wrap-anywhere">
              {target?.action === "Switch on" ? `Switching on “${target.account.name}” does not restore old tokens. Create new ones for your jobs.` :
                `${target?.action === "Delete" ? "Deleting" : "Switching off"} “${target?.account.name}” revokes all its tokens immediately. Rotate S3 keys and cluster logins separately.`}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" disabled={change.isPending} onClick={() => setTarget(null)}>Cancel</Button>
            <Button variant={target?.action === "Switch on" ? "default" : "destructive"} disabled={change.isPending} onClick={() => target && change.mutate(target)}>
              {target?.action}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
