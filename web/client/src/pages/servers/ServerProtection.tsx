import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { ShieldCheck, ShieldOff } from "lucide-react"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { Card } from "@/components/ui/card"
import { DetailItem, DetailList } from "@/components/detail-list"
import { apiFetch } from "@/lib/api"
import { timeAgo } from "@/lib/format"

type Protection = {
  state: "syncing" | "active" | "degraded"
  mode?: "shared"
  target: string
  rpoTargetMinutes: number
  lastSync: number
  failCount: number
  error?: string
}
type Result = { available: boolean; reason?: string; protection?: Protection | null }

const LABEL = { syncing: "First sync running", active: "Protected", degraded: "Protected, replication behind" }

// The add-on: automatic restart on another node if this node fails, with a copy of the disks there unless they are on
// shared storage.
export function ServerProtection({ pid, resourceId, blockedReason }: { pid: string; resourceId: string; blockedReason?: string }) {
  const qc = useQueryClient()
  const key = ["server-protection", pid, resourceId]
  const action = (name: string) =>
    apiFetch<{ result: Result }>(`/project/${pid}/cloud/${resourceId}/action`, { method: "POST", body: { action: name } }).then((r) => r.result)
  const { data, isLoading, error } = useQuery({
    queryKey: key,
    queryFn: () => action("GET_PROTECTION"),
    refetchInterval: (q) => (q.state.data?.protection?.state === "syncing" ? 5000 : 60000),
  })
  const change = useMutation({
    mutationFn: action,
    onSuccess: (r) => {
      qc.setQueryData(key, r)
      if (!r.protection) toast.success("Protection removed")
      else if (r.protection.mode === "shared") toast.success("Protection is on")
      else toast.success("Protection is starting: the first sync can take a while")
    },
    onError: (e: Error) => toast.error(e.message),
  })
  if (isLoading) return null
  if (error) return <p className="text-sm text-muted-foreground">{(error as Error).message}</p>
  const p = data?.protection
  return (
    <Card className="gap-0 overflow-hidden py-0">
      <h2 className="text-eyebrow flex min-h-11 items-center border-b border-border-strong px-5 py-2">Protection</h2>
      <div className="grid gap-4 p-5 text-sm">
        <p className="max-w-3xl text-muted-foreground">
          If this server's host fails, the server restarts on another one. On local disks that takes a copy on a second
          host, with the data as of the last sync: anything written after that is lost, and it is billed per replicated
          GiB once the first sync is done. On shared storage every host already reaches the disks: nothing is copied, the
          restart is like a power cut, and there is no charge.
        </p>
        {p ? (
          <DetailList className="max-w-3xl">
            <DetailItem label="Status">{LABEL[p.state]}</DetailItem>
            {p.mode === "shared" ? (
              <DetailItem label="Disks">On shared storage, no copy needed</DetailItem>
            ) : (
              <>
                <DetailItem label="Copy on" mono>{p.target}</DetailItem>
                <DetailItem label="Target data loss">At most {p.rpoTargetMinutes} minutes</DetailItem>
                <DetailItem label="Last sync">{p.lastSync ? timeAgo(new Date(p.lastSync * 1000)) : "Not yet"}</DetailItem>
              </>
            )}
          </DetailList>
        ) : null}
        {p?.error ? (
          <Alert variant="destructive">
            <AlertTitle>The last sync failed</AlertTitle>
            <AlertDescription>{p.error}</AlertDescription>
          </Alert>
        ) : null}
        {!p && (blockedReason || (data && !data.available)) ? <p className="text-muted-foreground">{blockedReason || data?.reason}</p> : null}
        <div>
          {p ? (
            <Button variant="outline" size="sm" disabled={change.isPending} onClick={() => change.mutate("DISABLE_PROTECTION")}>
              <ShieldOff className="size-4" /> Remove protection
            </Button>
          ) : (
            <Button size="sm" disabled={!!blockedReason || change.isPending || !data?.available} onClick={() => change.mutate("ENABLE_PROTECTION")}>
              <ShieldCheck className="size-4" /> Enable protection
            </Button>
          )}
        </div>
      </div>
    </Card>
  )
}
