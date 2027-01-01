import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import { Label } from "@/components/ui/label"
import { apiFetch } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"
import { fmtBytes, fmtDateTime } from "@/lib/format"

type Outcome = "present" | "absent" | "gone"
type ISOCopy = {
  id: string; projectId: string; state: "checking" | "deleting"; attempt: string; clusterKey: string; backing: string
  node: string; storage: string; startedAt: string; sizeBytes: number; sha256: string; taskNodes: string; taskDigest: string
}

// Copies and removals that Proxmox has not confirmed. The operator can settle a lost reply or write off lost storage.
export function ProviderISOCopies({ id }: { id: string }) {
  const path = `/admin/service/${id}/media-attempts`
  const qc = useQueryClient()
  const { data: me } = useAdminMe()
  const canManage = hasPermission(me?.permissions ?? [], "admin:service:manage")
  const copies = useQuery({
    queryKey: ["admin-get", path],
    queryFn: () => apiFetch<ISOCopy[]>(path),
    enabled: canManage,
    staleTime: 0,
    refetchInterval: (q) => q.state.data?.length ? 15000 : false,
  })
  const resolve = useMutation({
    mutationFn: ({ copy, outcome }: { copy: ISOCopy; outcome: Outcome }) => apiFetch(`${path}/${encodeURIComponent(copy.id)}/resolve`, {
      method: "POST",
      body: { projectId: copy.projectId, attempt: copy.attempt, clusterKey: copy.clusterKey, backing: copy.backing, outcome },
    }),
    onSettled: () => Promise.all([path, `/admin/service/${id}/media-catalog`].map((key) => qc.invalidateQueries({ queryKey: ["admin-get", key] }))),
  })
  if (!canManage || !copies.error && !copies.data?.length) return null

  return (
    <Card>
      <CardHeader>
        <CardTitle>Unconfirmed ISO copies</CardTitle>
      </CardHeader>
      <CardContent className="grid gap-4 text-sm">
        <p className="text-muted-foreground">The API checks these every ten minutes. An unfinished copy blocks other uploads to this provider until it is settled.</p>
        {copies.error && <p role="alert">Could not list unconfirmed copies: {copies.error.message}</p>}
        {resolve.error && <p role="alert" className="text-destructive">{resolve.error.message}</p>}
        <ul aria-label="Unconfirmed ISO copies" className="divide-y">
          {copies.data?.map((copy) => (
            <CopyRow key={`${copy.id}/${copy.state}`} copy={copy} disabled={resolve.isPending || !!copies.error} submit={(outcome) => resolve.mutate({ copy, outcome })} />
          ))}
        </ul>
      </CardContent>
    </Card>
  )
}

function CopyRow({ copy, disabled, submit }: { copy: ISOCopy; disabled: boolean; submit: (outcome: Outcome) => void }) {
  const [checked, setChecked] = useState(false)
  const [gone, setGone] = useState(false)
  const field = `iso-copy-${copy.id}`
  const removing = copy.state === "deleting"
  const facts: [string, string][] = [
    ["Project", copy.projectId || "Site catalog"], ["Node and storage", `${copy.node} · ${copy.storage}`], ["Started", fmtDateTime(copy.startedAt)],
    ["Size", fmtBytes(copy.sizeBytes)], ["SHA-256", copy.sha256], ["Cluster fingerprint", copy.clusterKey], ["Storage fingerprint", copy.backing],
    ...(copy.taskNodes ? [["Possible upload nodes", copy.taskNodes.replaceAll(",", ", ")] as [string, string]] : []),
  ]
  const outcomes: [Outcome, string][] = [["present", "The file is complete"], ["absent", "There is no file"]]
  return (
    <li className="grid justify-items-start gap-2 py-3">
      <div className="flex flex-wrap items-center gap-2">
        <span className="min-w-0 break-all font-medium">{copy.attempt}</span>
        <Badge variant="outline" role="status">{removing ? "Removing" : "Checking"}</Badge>
      </div>
      <dl className="grid gap-x-4 gap-y-1 sm:grid-cols-[auto_1fr]">
        {facts.map(([name, value]) => <div key={name} className="contents"><dt className="text-muted-foreground">{name}</dt><dd className="break-all">{value}</dd></div>)}
      </dl>
      {!removing && (copy.taskDigest ? <p className="text-muted-foreground">Proxmox named the task of this copy, so the API settles it when that task and the storage can be read.</p> : <>
        <div className="flex items-start gap-2">
          <Checkbox id={field} checked={checked} onCheckedChange={(value) => setChecked(value === true)} disabled={disabled} />
          <Label htmlFor={field}>I inspected the storage and every possible upload node: no upload is running, and a file that exists has this SHA-256.</Label>
        </div>
        <div className="flex flex-wrap gap-2">
          {outcomes.map(([outcome, label]) => (
            <Button key={outcome} size="sm" variant="outline" disabled={disabled || !checked} aria-label={`${label}: ${copy.attempt}`} onClick={() => submit(outcome)}>{label}</Button>
          ))}
        </div>
      </>)}
      <div className="flex items-start gap-2">
        <Checkbox id={`${field}-gone`} checked={gone} onCheckedChange={(value) => setGone(value === true)} disabled={disabled} />
        <Label htmlFor={`${field}-gone`}>{removing
          ? "The original storage is permanently lost or was replaced. This ends the charge and removes the entry; it deletes no file."
          : "The original storage is permanently lost or was replaced. This removes the entry and releases its quota; it deletes no file."}</Label>
      </div>
      <Button size="sm" variant="outline" disabled={disabled || !gone} aria-label={`The copy is gone: ${copy.attempt}`} onClick={() => submit("gone")}>The copy is gone</Button>
    </li>
  )
}
