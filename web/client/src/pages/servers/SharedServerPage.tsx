import { useEffect, useState } from "react"
import { Link, useParams } from "react-router-dom"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Play, RefreshCw, RotateCw, Square } from "lucide-react"
import { toast } from "sonner"
import { DetailItem, DetailList } from "@/components/detail-list"
import { StatusBadge } from "@/components/status-badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Skeleton } from "@/components/ui/skeleton"
import { ApiError, apiFetch } from "@/lib/api"
import { fmtDateTime, fmtGiB, fmtMiB } from "@/lib/format"
import type { SharedServer } from "@/lib/types"
import { BrandShell } from "@/pages/Home"

const ACTIONS = [
  { action: "START", title: "Start server", button: "Start", label: "start this server", icon: Play, idle: "ACTIVE" },
  { action: "STOP", title: "Stop server", button: "Stop", label: "stop this server", icon: Square, idle: "SHUTOFF" },
  { action: "REBOOT", title: "Restart server", button: "Restart", label: "restart this server", icon: RotateCw, idle: "SHUTOFF" },
] as const

const gone = (e: unknown) => e instanceof ApiError && e.status === 404

// One server somebody was given access to, for a person who may be in no project: outside of the project pages.
export default function SharedServerPage() {
  const { id = "" } = useParams()
  const qc = useQueryClient()
  const [pending, setPending] = useState<(typeof ACTIONS)[number] | null>(null)
  const act = useMutation({
    mutationFn: ({ action }: (typeof ACTIONS)[number]) => apiFetch(`/shared-servers/${id}/action`, { method: "POST", body: { action } }),
    onSuccess: (_, a) => toast.success(`${a.button} requested`),
    onError: (e: Error) => toast.error(e.message),
    onSettled: () => qc.invalidateQueries({ queryKey: ["shared-server", id] }),
  })
  const { data: server, error, refetch } = useQuery({
    queryKey: ["shared-server", id],
    queryFn: () => apiFetch<SharedServer>(`/shared-servers/${id}`),
    retry: false,
    // The answer to an action comes before the server has started or stopped: look often for a minute after it.
    refetchInterval: (q) => gone(q.state.error) ? false : act.isPending || Date.now() - act.submittedAt < 60_000 ? 5_000 : 30_000,
  })
  const ended = gone(error)
  const operates = !ended && server?.level === "operate"
  // The level went down while the confirmation was open: it goes too, and does not come back with the level.
  if (pending && !operates) setPending(null)
  // The access ended or was taken away: the lists must not offer it again.
  useEffect(() => {
    if (ended) void qc.invalidateQueries({ queryKey: ["shared-servers"] })
  }, [ended, qc])

  return (
    <BrandShell>
      <Card>
        {ended ? (
          <CardHeader>
            <CardTitle className="font-display text-2xl font-semibold tracking-tight">No access</CardTitle>
            <CardDescription role="status">You no longer have access to this server.</CardDescription>
          </CardHeader>
        ) : server ? (
          <>
            <CardHeader>
              <div className="text-eyebrow">Shared server</div>
              <CardTitle className="font-display text-2xl font-semibold tracking-tight break-words">{server.name}</CardTitle>
              <div><StatusBadge status={server.status} /></div>
              <div className="horizon mt-2" />
            </CardHeader>
            <CardContent className="space-y-6">
              <DetailList>
                <DetailItem label="Addresses" mono>{server.addresses?.join(", ") || "None"}</DetailItem>
                <DetailItem label="Size">{server.vcpus} vCPU · {fmtMiB(server.memoryMB)} · {fmtGiB(server.diskGB)}</DetailItem>
                <DetailItem label="Project">{server.projectName}</DetailItem>
                <DetailItem label="Organization">{server.organizationName}</DetailItem>
                <DetailItem label="Access until">{server.expiresAt ? fmtDateTime(server.expiresAt) : "No end date"}</DetailItem>
              </DetailList>
              {operates && (
                <div className="flex flex-wrap gap-2">
                  {ACTIONS.map((a) => (
                    <Button key={a.action} variant="outline" disabled={act.isPending || server.status === a.idle} onClick={() => setPending(a)}>
                      <a.icon className="size-4" /> {a.button}
                    </Button>
                  ))}
                </div>
              )}
            </CardContent>
          </>
        ) : error ? (
          <>
            <CardHeader>
              <CardTitle className="font-display text-2xl font-semibold tracking-tight">This server could not be loaded</CardTitle>
              <CardDescription role="alert">{error.message}</CardDescription>
            </CardHeader>
            <CardContent>
              <Button variant="outline" className="w-full" onClick={() => void refetch()}>
                <RefreshCw className="size-4" /> Try again
              </Button>
            </CardContent>
          </>
        ) : (
          <CardContent className="space-y-3">
            <Skeleton className="h-7 w-48" />
            <Skeleton className="h-24 w-full" />
          </CardContent>
        )}
      </Card>
      <Link to="/" className="text-center text-sm underline underline-offset-4">Back to the start page</Link>

      <Dialog open={!!pending} onOpenChange={(o) => !o && setPending(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{pending?.title}</DialogTitle>
            <DialogDescription>Are you sure you want to {pending?.label}?</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setPending(null)}>Cancel</Button>
            <Button onClick={() => { if (pending) act.mutate(pending); setPending(null) }}>{pending?.title}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </BrandShell>
  )
}
