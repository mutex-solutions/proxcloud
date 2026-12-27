// "Use in cluster": the portal writes a pull login of the project's registry into a namespace of one of its clusters.
import { useContext, useId, useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Boxes, TriangleAlert } from "lucide-react"

import { Alert, AlertDescription } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { apiFetch } from "@/lib/api"
import { LocationContext, locationName, useProjectServices } from "@/lib/hooks"
import type { RegistryTarget } from "./useRegistry"
import type { CloudResource } from "@/lib/types"
import { Snippet } from "@/pages/platform/SandboxApiKeys"

type Access = { namespace: string; secretName: string; tokenId: string; tokenName: string }

// Two clusters can have one name, so the id is there too.
const label = (c: CloudResource) => (c.data?.cluster?.name ? `${c.data.cluster.name} (${c.externalId})` : c.externalId)

function UseInClusterDialog({ pid, target, onClose }: { pid: string; target: RegistryTarget; onClose: () => void }) {
  const qc = useQueryClient()
  const id = useId()
  const places = useContext(LocationContext)
  const services = useProjectServices(places ? pid : "")
  // Any cluster in the project can pull from the selected registry.
  const clusters = useQuery({
    queryKey: ["cloud", pid, "KUBERNETES_CLUSTER"],
    queryFn: () => apiFetch<CloudResource[]>(`/project/${pid}/resource?type=KUBERNETES_CLUSTER`, { method: "POST" }),
  })
  const [picked, setPicked] = useState("")
  const [namespace, setNamespace] = useState("default")
  // The only cluster needs no choice.
  const clusterId = picked || (clusters.data?.length === 1 ? clusters.data[0].id : "")
  const give = useMutation({
    mutationFn: () => apiFetch<Access>(`/project/${pid}/registry/cluster-access`, { method: "POST", cloud: target.cloud, body: { clusterId, namespace: namespace.trim() } }),
    // Also after an error: a cluster whose answer was lost has a token in the list.
    onSettled: () => void qc.invalidateQueries({ queryKey: ["registry", pid, "tokens"] }),
  })
  const made = give.data
  const cluster = clusters.data?.find((c) => c.id === clusterId)
  return (
    <Dialog open onOpenChange={(o) => !o && !give.isPending && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{made ? "The cluster can pull" : "Use in cluster"}</DialogTitle>
          <DialogDescription className="wrap-anywhere">
            {made
              ? `The namespace ${made.namespace} has the Secret ${made.secretName}. Name it in every pod that uses an image of this project:`
              : "Puts a login that can only pull this project's images into one namespace of a cluster, as the Secret proxcloud-registry."}
          </DialogDescription>
        </DialogHeader>
        {made ? (
          <div className="grid min-w-0 grid-cols-1 gap-4 text-sm">
            <Snippet label="pod settings" text={`spec:\n  imagePullSecrets:\n    - name: ${made.secretName}`} />
            <p className="text-muted-foreground wrap-anywhere">
              In a Deployment these lines go under spec.template. To end the access, revoke the access token
              "{made.tokenName}"{cluster && ` of ${cluster.externalId}`}. It also ends when the cluster is deleted.
            </p>
          </div>
        ) : (
          <form id={`${id}-form`} className="grid gap-4" onSubmit={(e) => { e.preventDefault(); give.mutate() }}>
            <div className="grid gap-2">
              <Label htmlFor={`${id}-cluster`}>Cluster</Label>
              <Select value={clusterId} onValueChange={setPicked} disabled={!clusters.data?.length}>
                <SelectTrigger id={`${id}-cluster`} className="w-full">
                  <SelectValue placeholder={clusters.isPending ? "Loading clusters…" : clusters.data?.length ? "Choose a cluster" : "No cluster in this project"} />
                </SelectTrigger>
                <SelectContent>
                  {clusters.data?.map((c) => {
                    const at = services.data?.find((s) => s.id === c.serviceId)?.location
                    const place = places?.byService.get(c.serviceId ?? "") ?? places?.choices.find((p) => p.location === at)
                    const location = place ? locationName(place) : places && (at || c.region)
                    return <SelectItem key={c.id} value={c.id}>{label(c)}{location && ` · ${location}`}</SelectItem>
                  })}
                </SelectContent>
              </Select>
            </div>
            <div className="grid gap-2">
              <Label htmlFor={`${id}-namespace`}>Namespace</Label>
              <Input
                id={`${id}-namespace`} value={namespace} maxLength={63} autoCapitalize="none" spellCheck={false}
                aria-describedby={`${id}-hint`} onChange={(e) => setNamespace(e.target.value)}
              />
              <p id={`${id}-hint`} className="text-xs text-muted-foreground">
                The namespace must exist. This replaces only the login for this registry.
              </p>
            </div>
            {(give.error || clusters.error) && (
              <Alert variant="destructive">
                <TriangleAlert aria-hidden="true" />
                <AlertDescription>
                  <p className="wrap-anywhere">{give.error?.message ?? `Could not load clusters: ${clusters.error?.message}`}</p>
                  {!give.error && <Button type="button" size="sm" variant="outline" onClick={() => void clusters.refetch()}>Retry clusters</Button>}
                </AlertDescription>
              </Alert>
            )}
          </form>
        )}
        <DialogFooter>
          {made ? <Button onClick={onClose}>Done</Button> : (
            <>
              <Button variant="outline" disabled={give.isPending} onClick={onClose}>Cancel</Button>
              <Button type="submit" form={`${id}-form`} disabled={!clusterId || !namespace.trim() || give.isPending}>
                {give.isPending ? "Giving access…" : "Give access"}
              </Button>
            </>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

export function UseInCluster({ pid, target }: { pid: string; target: RegistryTarget }) {
  const [open, setOpen] = useState(false)
  return (
    <>
      <Button variant="outline" onClick={() => setOpen(true)}><Boxes aria-hidden="true" /> Use in cluster</Button>
      {open && <UseInClusterDialog pid={pid} target={target} onClose={() => setOpen(false)} />}
    </>
  )
}
