import { useId, useMemo, useState } from "react"
import { useSearchParams } from "react-router-dom"
import { useMutation, useQuery } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import { DataTable } from "@/components/data-table"
import { PageHeader } from "@/components/layout/PageHeader"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { apiFetch } from "@/lib/api"
import { fmtDateTime } from "@/lib/format"
import { useUIMenu } from "@/lib/hooks"
import { Snippet } from "@/pages/platform/SandboxApiKeys"
import { RegistryClusterPicker } from "@/pages/registry/UseInCluster"
import { useRegistryClusters } from "@/pages/registry/useRegistry"
import { AccountTokens, type ServiceAccount } from "./AccessTokens"
import { useAccess, useOrg } from "./useOrg"
import { githubSnippet, podSnippet } from "./workload-snippets"

type Pod = { kind: "kubernetes"; clusterId: string; namespace: string; account: string }
type GitHub = { kind: "github"; repository: string; branch: string }
export type NewWorkloadRule = Pod | (Omit<GitHub, "branch"> & { branch?: string })
export type WorkloadRule = (Pod & { clusterName?: string } | GitHub) & {
  id: string
  audience: string
  tokenUrl: string
  madeBy: string
  createdAt: string
  lastUsedAt?: string
  lastRefusedAt?: string
  lastRefusal?: string
}

const path = (pid: string, account: ServiceAccount) => `/project/${pid}/service-accounts/${encodeURIComponent(account.id)}/workloads`
const identity = (rule: WorkloadRule) => rule.kind === "kubernetes"
  ? `${rule.clusterName || rule.clusterId} / ${rule.namespace} / ${rule.account}`
  : `${rule.repository} / ${rule.branch}`

function useWorkloadRules(pid: string, account: ServiceAccount, enabled: boolean) {
  return useQuery({
    queryKey: ["service-account-workloads", pid, account.id],
    queryFn: () => apiFetch<WorkloadRule[]>(path(pid, account)),
    enabled, retry: false, gcTime: 0,
  })
}

function PodFields({ pid, id, pending, clusterId, setClusterId, namespace, setNamespace, account, setAccount }: {
  pid: string; id: string; pending: boolean; clusterId: string; setClusterId: (s: string) => void
  namespace: string; setNamespace: (s: string) => void; account: string; setAccount: (s: string) => void
}) {
  const clusters = useRegistryClusters(pid)
  const namePattern = "[a-z0-9](?:[a-z0-9\\-]{0,61}[a-z0-9])?"
  return <>
    <RegistryClusterPicker pid={pid} id={`${id}-cluster`} value={clusterId} onChange={setClusterId} clusters={clusters} disabled={pending} />
    {clusters.error && <p role="alert" className="text-sm text-destructive-text">
      Could not load clusters: {clusters.error.message} <Button type="button" variant="outline" size="sm" onClick={() => void clusters.refetch()}>Retry</Button>
    </p>}
    <div className="grid gap-2">
      <Label htmlFor={`${id}-namespace`}>Namespace</Label>
      <Input id={`${id}-namespace`} value={namespace} onChange={(e) => setNamespace(e.target.value)} disabled={pending} required pattern={namePattern} maxLength={63} />
    </div>
    <div className="grid gap-2">
      <Label htmlFor={`${id}-account`}>Kubernetes service account</Label>
      <Input id={`${id}-account`} value={account} onChange={(e) => setAccount(e.target.value)} disabled={pending} required pattern={namePattern} maxLength={63} />
    </div>
    <p className="text-sm text-warning-text">Anybody who can create pods in this namespace can act as this service account.</p>
  </>
}

function AddWorkload({ pid, account, close, added }: {
  pid: string; account: ServiceAccount; close: () => void; added: (rule: WorkloadRule) => void
}) {
  const id = useId()
  const [kind, setKind] = useState<NewWorkloadRule["kind"]>("kubernetes")
  const [clusterId, setClusterId] = useState("")
  const [namespace, setNamespace] = useState("")
  const [podAccount, setPodAccount] = useState("")
  const [repository, setRepository] = useState("")
  const [branch, setBranch] = useState("main")
  const create = useMutation({
    mutationFn: (body: NewWorkloadRule) => apiFetch<WorkloadRule>(path(pid, account), { method: "POST", body }),
    onSuccess: added,
  })
  const pod = kind === "kubernetes"
  const ready = pod ? clusterId && namespace && podAccount : repository.trim()
  return (
    <Dialog open onOpenChange={(open) => !open && !create.isPending && close()}>
      <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Add workload</DialogTitle>
          <DialogDescription className="wrap-anywhere">Let a workload act as {account.name} without storing a ProxCloud key.</DialogDescription>
        </DialogHeader>
        <form className="grid gap-4" onSubmit={(e) => {
          e.preventDefault()
          if (!ready || create.isPending) return
          create.mutate(kind === "kubernetes" ? { kind, clusterId, namespace, account: podAccount }
            : { kind, repository: repository.trim(), branch: branch.trim() || "main" })
        }}>
          <div className="grid gap-2">
            <Label htmlFor={`${id}-kind`}>Workload kind</Label>
            <Select value={kind} onValueChange={(value) => { setKind(value === "github" ? "github" : "kubernetes"); create.reset() }} disabled={create.isPending}>
              <SelectTrigger id={`${id}-kind`} className="w-full"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="kubernetes">Kubernetes pod</SelectItem>
                <SelectItem value="github">GitHub Actions</SelectItem>
              </SelectContent>
            </Select>
          </div>
          {pod ? <PodFields pid={pid} id={id} pending={create.isPending} clusterId={clusterId} setClusterId={setClusterId}
            namespace={namespace} setNamespace={setNamespace} account={podAccount} setAccount={setPodAccount} /> : <>
            <div className="grid gap-2">
              <Label htmlFor={`${id}-repository`}>Repository</Label>
              <Input id={`${id}-repository`} placeholder="owner/name" required maxLength={140} value={repository} onChange={(e) => setRepository(e.target.value)} disabled={create.isPending} />
            </div>
            <div className="grid gap-2">
              <Label htmlFor={`${id}-branch`}>Branch</Label>
              <Input id={`${id}-branch`} placeholder="main" maxLength={255} value={branch} onChange={(e) => setBranch(e.target.value)} disabled={create.isPending} />
            </div>
            <p className="text-sm text-warning-text">Anybody who can push to this branch can act as this service account.</p>
          </>}
          {create.error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">{create.error.message}</p>}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={create.isPending} onClick={close}>Cancel</Button>
            <Button type="submit" disabled={!ready || create.isPending}>{create.isPending ? "Adding…" : "Add workload"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function Setup({ rule, close }: { rule: WorkloadRule; close: () => void }) {
  const pod = rule.kind === "kubernetes"
  return (
    <Dialog open onOpenChange={(open) => !open && close()}>
      <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>Workload setup</DialogTitle>
          <DialogDescription className="wrap-anywhere">
            {pod ? `Apply this example in ${rule.clusterName || rule.clusterId}. The Kubernetes service account must already exist.`
              : `Save this workflow in .github/workflows/ in ${rule.repository}. It runs when you push to ${rule.branch}.`}
            {" This snippet contains no secrets."}
          </DialogDescription>
        </DialogHeader>
        <Snippet label={pod ? "pod manifest" : "GitHub workflow"} text={pod ? podSnippet(rule) : githubSnippet(rule)} />
        <DialogFooter><Button onClick={close}>Done</Button></DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

export function AccountDetails({ pid, account, creators }: { pid: string; account: ServiceAccount; creators: Map<string, string> }) {
  const [search, setSearch] = useSearchParams()
  const menu = useUIMenu(pid)
  const { org, isLoading: orgLoading } = useOrg(pid)
  const access = useAccess(pid, org)
  const rules = useWorkloadRules(pid, account, !!access)
  const tokens = <AccountTokens pid={pid} account={account} creators={creators} />
  const viewingWorkloads = search.get("accountTab") === "workloads"
  if (!access || (!access.workloadIdentity && !rules.data?.length)) {
    if (viewingWorkloads && (access ? rules.isPending : menu.isPending || orgLoading)) return <p role="status">Loading workloads…</p>
    return tokens
  }
  return (
    <Tabs value={viewingWorkloads ? "workloads" : "tokens"} onValueChange={(tab) => {
      const next = new URLSearchParams(search)
      if (tab === "workloads") next.set("accountTab", tab)
      else next.delete("accountTab")
      setSearch(next)
    }} className="gap-4">
      <TabsList variant="line" aria-label="Service account access">
        <TabsTrigger value="tokens">Tokens</TabsTrigger>
        <TabsTrigger value="workloads">Workloads</TabsTrigger>
      </TabsList>
      <TabsContent value="tokens">{tokens}</TabsContent>
      <TabsContent value="workloads" className="min-w-0">
        <Workloads pid={pid} account={account} creators={creators} enabled={access.workloadIdentity} rules={rules} />
      </TabsContent>
    </Tabs>
  )
}

function Workloads({ pid, account, creators, enabled, rules }: {
  pid: string; account: ServiceAccount; creators: Map<string, string>; enabled: boolean; rules: ReturnType<typeof useWorkloadRules>
}) {
  const [adding, setAdding] = useState(false)
  const [setup, setSetup] = useState<WorkloadRule | null>(null)
  const [target, setTarget] = useState<WorkloadRule | null>(null)
  const remove = useMutation({
    mutationFn: (rule: WorkloadRule) => apiFetch(`${path(pid, account)}/${encodeURIComponent(rule.id)}`, { method: "DELETE" }),
    onSuccess: () => {
      setTarget(null)
      void rules.refetch()
      toast.success("Workload removed")
    },
  })
  const columns = useMemo<ColumnDef<WorkloadRule>[]>(() => [
    { accessorFn: identity, id: "identity", header: "Workload", cell: ({ row: { original: rule } }) => (
      <div className="wrap-anywhere">
        <span className="font-medium">{identity(rule)}</span>
        <p className="text-muted-foreground">{rule.kind === "kubernetes" ? "Kubernetes pod" : "GitHub Actions"}</p>
      </div>
    ) },
    { accessorKey: "madeBy", header: "Created by", cell: ({ row: { original: rule } }) => (
      <span className="wrap-anywhere">{creators.get(rule.madeBy) ?? rule.madeBy}</span>
    ) },
    { accessorKey: "lastUsedAt", header: "Last used", cell: ({ row: { original: rule } }) => rule.lastUsedAt
      ? <time dateTime={rule.lastUsedAt}>{fmtDateTime(rule.lastUsedAt)}</time> : "Never" },
    { accessorKey: "lastRefusal", header: "Last refusal", cell: ({ row: { original: rule } }) => rule.lastRefusal ? (
      <div className="wrap-anywhere">
        <p>{rule.lastRefusal}</p>
        {rule.lastRefusedAt && <time className="text-muted-foreground" dateTime={rule.lastRefusedAt}>{fmtDateTime(rule.lastRefusedAt)}</time>}
      </div>
    ) : "None" },
    { id: "actions", header: () => null, meta: { width: "w-44" }, cell: ({ row: { original: rule } }) => (
      <div className="flex flex-wrap justify-end gap-1">
        <Button size="sm" variant="outline" onClick={() => setSetup(rule)} aria-label={`Show setup for ${identity(rule)}`}>Show setup</Button>
        <Button size="sm" variant="ghost" onClick={() => setTarget(rule)} aria-label={`Remove ${identity(rule)}`}>Remove</Button>
      </div>
    ) },
  ], [creators])
  const full = account.level === "full"
  return (
    <>
      <PageHeader title={`Workloads for ${account.name}`} description="Let Kubernetes pods and GitHub Actions use this service account without a stored key."
        actions={<>
          <Button size="sm" variant="outline" disabled={rules.isFetching} onClick={() => void rules.refetch()}>Refresh</Button>
          {enabled && <Button size="sm" disabled={full || account.disabled || !!rules.error} onClick={() => setAdding(true)}>Add workload</Button>}
        </>}
      />
      {full && <p className="mb-3 text-sm text-warning-text">Full access accounts cannot have workloads. Use a Read or Manage account.</p>}
      {account.disabled && <p className="mb-3 text-sm text-warning-text">This service account gives no tokens while switched off.</p>}
      {!enabled && <p className="mb-3 text-sm text-warning-text">The operator switched off workload identity. You can still remove existing rules.</p>}
      {rules.error ? <p role="alert" className="text-sm text-destructive-text wrap-anywhere">Could not load workloads: {rules.error.message}</p> : (
        <DataTable columns={columns} data={rules.data} isLoading={rules.isPending} empty="No workloads" />
      )}
      {adding && <AddWorkload pid={pid} account={account} close={() => setAdding(false)} added={(rule) => {
        setAdding(false)
        setSetup(rule)
        void rules.refetch()
        toast.success("Workload added")
      }} />}
      {setup && <Setup rule={setup} close={() => setSetup(null)} />}
      {target && (
        <Dialog open onOpenChange={(open) => { if (!open && !remove.isPending) { setTarget(null); remove.reset() } }}>
          <DialogContent>
            <DialogHeader>
              <DialogTitle>Remove workload?</DialogTitle>
              <DialogDescription className="wrap-anywhere">Removing {identity(target)} ends its ProxCloud tokens immediately.</DialogDescription>
            </DialogHeader>
            {remove.error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">{remove.error.message}</p>}
            <DialogFooter>
              <Button variant="outline" disabled={remove.isPending} onClick={() => { setTarget(null); remove.reset() }}>Cancel</Button>
              <Button variant="destructive" disabled={remove.isPending} onClick={() => remove.mutate(target)}>Remove</Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}
    </>
  )
}
