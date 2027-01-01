import { useId, useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Boxes, TriangleAlert } from "lucide-react"
import { Link } from "react-router-dom"

import { WhileMayManage } from "@/components/while-allowed"
import { Alert, AlertDescription } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ApiError, apiFetch } from "@/lib/api"
import { useRegistryClusters, type RegistryTarget } from "./useRegistry"
import { PullSecretDialog, RegistryClusterPicker } from "./UseInCluster"

type Scope = "cluster" | "namespaces"
export type RegistryAttachment = {
  clusterId: string; clusterName: string; scope: Scope; namespaces: string[]
  state: "ready" | "waitingForNodes" | "needsUpdate" | "tooOld" | "ruleMissing" | "unreachable"
  readyNodes: number; totalNodes: number; lastUsedAt?: string
}

const namespaceName = /^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$/

function AttachmentForm({ pid, target, edit, rows, onClose, onSaved, onSecret }: {
  pid: string; target: RegistryTarget; edit?: RegistryAttachment; rows?: RegistryAttachment[]
  onClose: () => void; onSaved: (id: string) => void; onSecret: () => void
}) {
  const id = useId()
  const [picked, setPicked] = useState("")
  const [scope, setScope] = useState<Scope>(edit?.scope ?? "namespaces")
  const [names, setNames] = useState<string[]>(edit?.namespaces ?? [])
  const [typed, setTyped] = useState("")
  const clusters = useRegistryClusters(pid)
  const clusterId = edit?.clusterId ?? (picked || (clusters.data?.length === 1 ? clusters.data[0].id : ""))
  const existing = !edit && rows?.find((row) => row.clusterId === clusterId)
  const base = `/project/${pid}/registry/attachments/${encodeURIComponent(clusterId)}`
  const namespaces = useQuery({
    queryKey: ["registry", pid, "attachments", "namespaces", clusterId, ...target.key],
    queryFn: () => apiFetch<string[]>(`${base}/namespaces${target.search}`, { cloud: target.cloud }),
    enabled: !!clusterId && scope === "namespaces" && !existing,
    retry: (count, err) => !(err instanceof ApiError && err.status === 409) && count < 1,
  })
  const name = typed.trim()
  const selected = name && !names.includes(name) ? [...names, name] : names
  const valid = scope === "cluster" || selected.length > 0 && selected.length <= 100 && (!name || namespaceName.test(name))
  const visibleNames = [...new Set([...names, ...(namespaces.data ?? [])])].sort()
  const apply = useMutation({
    mutationFn: () => apiFetch(`${base}${target.search}`, {
      method: "PUT", cloud: target.cloud, body: { scope, namespaces: scope === "namespaces" ? selected : [] },
    }),
    onSuccess: () => onSaved(clusterId),
  })
  const toggle = (ns: string) => setNames((old) => old.includes(ns) ? old.filter((n) => n !== ns) : [...old, ns])
  return (
    <Dialog open onOpenChange={(open) => !open && !apply.isPending && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{edit ? "Edit cluster attachment" : "Use in cluster"}</DialogTitle>
          <DialogDescription>Give a managed cluster in this project pull-only access without creating an image pull Secret.</DialogDescription>
        </DialogHeader>
        <form id={`${id}-form`} className="grid min-w-0 gap-4" onSubmit={(e) => {
          e.preventDefault()
          if (clusterId && valid && !existing && !apply.isPending) apply.mutate()
        }}>
          {edit ? <p className="text-sm font-medium wrap-anywhere">{edit.clusterName}</p> : (
            <RegistryClusterPicker pid={pid} id={`${id}-cluster`} clusters={clusters} value={clusterId} disabled={apply.isPending} onChange={(next) => {
              setPicked(next); setNames([]); setTyped(""); apply.reset()
            }} />
          )}
          {existing ? <p className="text-sm text-muted-foreground">This cluster is already attached. Close this dialog and choose Edit to change its access.</p> : (
            <fieldset className="grid min-w-0 gap-2 text-sm" disabled={apply.isPending}>
              <legend className="mb-2 font-medium">Access scope</legend>
              <label className="flex items-center gap-2">
                <input type="radio" name={`${id}-scope`} checked={scope === "cluster"} onChange={() => setScope("cluster")} />
                Whole cluster, including future namespaces
              </label>
              <label className="flex items-center gap-2">
                <input type="radio" name={`${id}-scope`} checked={scope === "namespaces"} onChange={() => setScope("namespaces")} />
                Chosen namespaces
              </label>
              {scope === "namespaces" && clusterId && (
                <div className="mt-1 grid min-w-0 gap-2">
                  {namespaces.isFetching && <p role="status" className="text-muted-foreground">Loading namespaces…</p>}
                  {namespaces.error && <p role="status" className="text-muted-foreground">Couldn't load namespaces. You can still type a name.</p>}
                  {visibleNames.length > 0 && (
                    <div className="grid max-h-32 gap-2 overflow-y-auto p-1">
                      {visibleNames.map((ns) => (
                        <label key={ns} className="flex items-center gap-2 wrap-anywhere">
                          <input type="checkbox" checked={names.includes(ns)} onChange={() => toggle(ns)} />{ns}
                        </label>
                      ))}
                    </div>
                  )}
                  <Label htmlFor={`${id}-name`}>Namespace name</Label>
                  <div className="flex min-w-0 gap-2">
                    <Input id={`${id}-name`} className="min-w-0" value={typed} maxLength={63} autoCapitalize="none" spellCheck={false}
                      aria-describedby={`${id}-hint`} onChange={(e) => setTyped(e.target.value)} />
                    <Button type="button" variant="outline" disabled={!namespaceName.test(name) || selected.length > 100} onClick={() => {
                      setNames(selected); setTyped("")
                    }}>Add</Button>
                  </div>
                  <p id={`${id}-hint`} className="text-xs text-muted-foreground">Names can be added before the namespace exists. Use up to 100 names with lowercase letters, digits and hyphens.</p>
                </div>
              )}
            </fieldset>
          )}
          {(apply.error || (!edit && clusters.error)) && <Alert variant="destructive">
            <TriangleAlert aria-hidden="true" />
            <AlertDescription>
              {apply.error?.message ?? `Could not load clusters: ${clusters.error?.message}`}
              {!apply.error && <Button type="button" size="sm" variant="outline" onClick={() => void clusters.refetch()}>Retry clusters</Button>}
            </AlertDescription>
          </Alert>}
        </form>
        {!edit && <Button className="justify-self-start text-left whitespace-normal" type="button" variant="link" onClick={onSecret} disabled={apply.isPending}>
          Other ways: a pull Secret in a namespace
        </Button>}
        <DialogFooter>
          <Button variant="outline" onClick={onClose} disabled={apply.isPending}>Cancel</Button>
          <Button type="submit" form={`${id}-form`} disabled={!clusterId || !valid || !!existing || apply.isPending}>
            {apply.isPending ? "Saving…" : edit ? "Save access" : "Attach"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function stateText(a: RegistryAttachment) {
  switch (a.state) {
    case "ready": return `${a.readyNodes} of ${a.totalNodes} nodes ready`
    case "waitingForNodes": return `${a.readyNodes} of ${a.totalNodes} nodes ready. Pods on other nodes cannot pull by identity yet.`
    case "needsUpdate": return "Update the cluster platform to configure identity for this registry."
    case "tooOld": return "Needs Kubernetes 1.35 or later."
    case "ruleMissing": return "The cluster lost a rule the registry needs."
    default: return "Couldn't check cluster readiness."
  }
}

export function RegistryAttachments({ pid, target, imagePrefix, canCreate }: {
  pid: string; target: RegistryTarget; imagePrefix?: string; canCreate: boolean
}) {
  const qc = useQueryClient()
  const [mode, setMode] = useState<"new" | "secret" | "edit" | "saved" | null>(null)
  const [edit, setEdit] = useState<RegistryAttachment>()
  const [saved, setSaved] = useState("")
  const [detach, setDetach] = useState<RegistryAttachment>()
  const path = `/project/${pid}/registry/attachments`
  const key = ["registry", pid, "attachments", ...target.key]
  const attachments = useQuery({
    queryKey: key,
    queryFn: () => apiFetch<RegistryAttachment[]>(`${path}${target.search}`, { cloud: target.cloud }),
    retry: false,
  })
  const refresh = () => void qc.invalidateQueries({ queryKey: key, exact: true })
  const change = useMutation({
    mutationFn: ({ row, repair }: { row: RegistryAttachment; repair: boolean }) => apiFetch(
      `${path}/${encodeURIComponent(row.clusterId)}${repair ? "/repair" : ""}${target.search}`,
      { method: repair ? "POST" : "DELETE", cloud: target.cloud },
    ),
    onSuccess: () => { setDetach(undefined); refresh() },
  })
  const close = () => setMode(null)
  const savedRow = attachments.data?.find((a) => a.clusterId === saved)
  if (attachments.error instanceof ApiError && attachments.error.status === 403) return null
  if (!canCreate && !attachments.data?.length && !mode) return null
  return (
    <section aria-label="Cluster attachments" className="grid min-w-0 gap-3 border bg-card p-4">
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div>
          <h2 className="font-medium">Cluster attachments</h2>
          <p className="text-sm text-muted-foreground">Allow managed clusters to pull images without a pull Secret.</p>
        </div>
        {canCreate && <Button variant="outline" onClick={() => setMode("new")}><Boxes aria-hidden="true" /> Use in cluster</Button>}
      </div>
      {attachments.error && <Alert variant="destructive"><TriangleAlert aria-hidden="true" /><AlertDescription>
        Could not load attachments: {attachments.error.message} <Button type="button" variant="outline" size="sm" onClick={refresh}>Retry attachments</Button>
      </AlertDescription></Alert>}
      {change.error && !detach && <Alert variant="destructive"><TriangleAlert aria-hidden="true" /><AlertDescription>{change.error.message}</AlertDescription></Alert>}
      {attachments.isPending && <p role="status" className="text-sm text-muted-foreground">Loading attachments…</p>}
      {attachments.data?.length === 0 && <p className="text-sm text-muted-foreground">No clusters attached.</p>}
      {!!attachments.data?.length && <ul className="grid min-w-0 gap-3">
        {attachments.data.map((a) => (
          <li key={a.clusterId} className="flex min-w-0 flex-wrap items-start justify-between gap-2 border-t pt-3 text-sm">
            <div className="min-w-0 space-y-1 wrap-anywhere">
              <Link className="font-medium underline" to={`/p/${pid}/kubernetes/${encodeURIComponent(a.clusterId)}`}>{a.clusterName}</Link>
              <p>{a.scope === "cluster" ? "Whole cluster, including future namespaces" : a.namespaces.join(", ")}</p>
              <p className="text-muted-foreground">{stateText(a)}</p>
              <p className="text-muted-foreground">Last identity use: {a.lastUsedAt ? new Date(a.lastUsedAt).toLocaleString() : "Never recorded"}</p>
            </div>
            <div className="flex flex-wrap gap-2">
              {(a.state === "needsUpdate" || a.state === "waitingForNodes") && <Button asChild variant="outline" size="sm"><Link to={`/p/${pid}/kubernetes/${encodeURIComponent(a.clusterId)}`}>Update nodes</Link></Button>}
              {a.state === "tooOld" && <Button asChild variant="outline" size="sm"><Link to={`/p/${pid}/kubernetes/${encodeURIComponent(a.clusterId)}`}>Upgrade Kubernetes</Link></Button>}
              {canCreate && a.state === "ruleMissing" && <Button variant="outline" size="sm" disabled={change.isPending} onClick={() => change.mutate({ row: a, repair: true })}>Repair</Button>}
              {canCreate && <Button variant="outline" size="sm" onClick={() => { setEdit(a); setMode("edit") }}>Edit</Button>}
              <Button variant="outline" size="sm" disabled={change.isPending} onClick={() => { change.reset(); setDetach(a) }}>Detach</Button>
            </div>
          </li>
        ))}
      </ul>}
      <WhileMayManage pid={pid}>
      {(mode === "new" || mode === "edit") && <AttachmentForm pid={pid} target={target} rows={attachments.data} edit={mode === "edit" ? edit : undefined}
        onClose={close} onSaved={(id) => { refresh(); setSaved(id); setMode("saved") }} onSecret={() => setMode("secret")} />}
      </WhileMayManage>
      {mode === "secret" && <PullSecretDialog pid={pid} target={target} onClose={close} />}
      {mode === "saved" && <Dialog open onOpenChange={(open) => !open && close()}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Cluster attachment saved</DialogTitle>
            <DialogDescription>Pods in the attached namespaces can pull with no imagePullSecrets once their nodes are ready.</DialogDescription>
          </DialogHeader>
          {imagePrefix && <p className="text-sm wrap-anywhere">Image address: <code>{imagePrefix}/&lt;repository&gt;:&lt;tag&gt;</code></p>}
          {savedRow && <p className="text-sm">{stateText(savedRow)}</p>}
          <DialogFooter><Button onClick={close}>Done</Button></DialogFooter>
        </DialogContent>
      </Dialog>}
      <WhileMayManage pid={pid}>
      {detach && <Dialog open onOpenChange={(open) => !open && !change.isPending && setDetach(undefined)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Detach cluster?</DialogTitle>
            <DialogDescription>End identity access for {detach.clusterName}. Running containers and separate pull Secrets are unaffected. Existing passes expire within five minutes.</DialogDescription>
          </DialogHeader>
          {change.error && <Alert variant="destructive"><TriangleAlert aria-hidden="true" /><AlertDescription>{change.error.message}</AlertDescription></Alert>}
          <DialogFooter>
            <Button variant="outline" onClick={() => setDetach(undefined)} disabled={change.isPending}>Cancel</Button>
            <Button variant="destructive" onClick={() => change.mutate({ row: detach, repair: false })} disabled={change.isPending}>
              {change.isPending ? "Detaching…" : "Detach"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>}
      </WhileMayManage>
    </section>
  )
}
