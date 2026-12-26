import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { ApiError, apiFetch } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"

type PeerFence = { current?: string[]; proposed?: string[]; unfenced?: string[]; warnings?: string[] }

export function PeerFences({ serviceId }: { serviceId: string }) {
  const { data: me } = useAdminMe()
  const canManage = hasPermission(me?.permissions, "admin:service:manage")
  const qc = useQueryClient()
  const path = `/admin/service/${serviceId}/peer-fence`
  const queryKey = ["es-live", serviceId, "peer-fence"]
  const plan = useQuery({ queryKey, queryFn: () => apiFetch<PeerFence | null>(path), staleTime: 0 })
  const save = useMutation({
    mutationFn: (confirmPeerBlockedCidrs: string[]) => apiFetch(path, { method: "PUT", body: { confirmPeerBlockedCidrs } }),
    onSuccess: () => {
      toast.success("Peer fence saved. Run a provider sync to apply it.")
      void qc.invalidateQueries({ queryKey: ["admin-get", `/admin/service/${serviceId}`] })
      return plan.refetch()
    },
    onError: (e) => {
      if (e instanceof ApiError && e.details?.peerFence) qc.setQueryData(queryKey, e.details.peerFence)
      else void plan.refetch()
    },
  })
  if (plan.error) return <p role="alert">Could not read the peer fence. <Button variant="outline" onClick={() => void plan.refetch()}>Try again</Button></p>
  if (!plan.data) return null
  const { current = [], proposed = [], unfenced, warnings } = plan.data
  const differs = current.join() !== proposed.join()
  const busy = plan.isFetching || save.isPending
  return (
    <Alert role="status" className="mb-4 break-words">
      <AlertTitle>Peer fence</AlertTitle>
      <AlertDescription className="min-w-0 gap-2">
        {unfenced?.length ? <p>Tenants here may reach these addresses at other locations: <span className="font-mono">{unfenced.join(", ")}</span></p> : null}
        <p>Saved: <span className="font-mono">{current.join(", ") || "None"}</span></p>
        {differs ? <>
          <p>The proposal differs. It uses saved settings. Nothing changes automatically.</p>
          <p>Proposed: <span className="font-mono">{proposed.join(", ") || "None"}</span></p>
          {proposed.length ? <p>Check that no public service still uses these addresses. Confirming replaces the saved list for this location only.</p> : null}
        </> : null}
        {warnings?.map((w) => <p key={w} className="text-warning-text">{w}</p>)}
        {save.error ? <p className="text-destructive-text">{save.error.message}</p> : null}
        <div className="flex flex-wrap gap-2">
          {canManage && differs && proposed.length > 0 ? <Button type="button" disabled={busy} onClick={() => save.mutate(proposed)}>Fence these addresses</Button> : null}
          {canManage && current.length > 0 ? <Button type="button" variant="outline" disabled={busy} onClick={() => save.mutate([])}>Remove peer fence</Button> : null}
          <Button type="button" variant="outline" disabled={busy} onClick={() => void plan.refetch()}>Refresh proposal</Button>
        </div>
      </AlertDescription>
    </Alert>
  )
}
