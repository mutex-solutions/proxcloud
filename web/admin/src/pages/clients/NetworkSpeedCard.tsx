import { useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { NetworkSpeedInput } from "@/components/network-speed-input"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger,
} from "@/components/ui/dialog"
import { Label } from "@/components/ui/label"
import { ApiError, apiFetch } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"
import { fmtDateTime, fmtMbps } from "@/lib/format"
import { useAdminGet } from "@/lib/hooks"
import { draftMbps, speedDraft } from "@/lib/network-speed"
import type { CloudResourceRow } from "./resourceFields"

// GET and PUT /admin/cloud-resource/{id}/network-speed (networkspeed.go).
type Speed = {
  mode: "flavor" | "own" | "unlimited"
  mbps?: number // wanted, 0 = no limit; absent: nobody set a speed
  flavorMbps?: number
  appliedMbps?: number // on every card; absent: not read yet, the cards differ, or there is no card
  applied: boolean
  by?: string
  at?: string
}

const shown = (mbps: number) => (mbps ? fmtMbps(mbps) : "No limit")
const inBrackets = (mbps?: number) => (mbps === undefined ? "no speed set" : shown(mbps).replace("No", "no"))

function inForce(s: Speed): string {
  if (s.appliedMbps !== undefined) return shown(s.appliedMbps)
  if (!s.applied) return "Being set"
  return s.mbps === undefined ? "Not set in the portal" : "No network card"
}

export function NetworkSpeedCard({ row, path }: { row: CloudResourceRow; path: string }) {
  const qc = useQueryClient()
  const { data: me } = useAdminMe()
  const speedPath = `${path}/network-speed`
  const { data: speed, error, isFetching, refetch } = useAdminGet<Speed>(speedPath, row.type === "SERVER" && !!row.serviceId)
  const [open, setOpen] = useState(false)
  const [mode, setMode] = useState<Speed["mode"]>("flavor")
  const [own, setOwn] = useState(speedDraft())

  const save = useMutation({
    mutationFn: (mbps: number | null) => apiFetch<Speed>(speedPath, { method: "PUT", body: { mbps } }),
    onSuccess: () => {
      toast.success("Network speed saved")
      setOpen(false)
    },
    // After an error too: what the server has now is then not known here.
    onSettled: () => {
      for (const p of [speedPath, path]) void qc.invalidateQueries({ queryKey: ["admin-get", p] })
    },
  })

  // 404: not a server of a Proxmox provider.
  if (error instanceof ApiError && error.status === 404) return null
  if (!speed && !error) return null

  const machine = !!(row.data?.server?.k8sCluster || row.data?.server?.loadBalancerId)
  const entered = draftMbps(own)
  const wanted = mode === "flavor" ? null : mode === "unlimited" ? 0 : entered || undefined // undefined: nothing to save yet
  const choice = (value: Speed["mode"], label: string) => (
    <label className="flex items-start gap-2 text-sm">
      <input type="radio" name="network-speed" value={value} checked={mode === value} onChange={() => setMode(value)} className="mt-0.5 size-4 accent-primary" />
      <span>{label}</span>
    </label>
  )

  return (
    <Card>
      <CardHeader className="flex flex-row items-center justify-between">
        <CardTitle className="text-base">Network speed</CardTitle>
        {speed && !machine && me && hasPermission(me.permissions ?? [], "admin:cloud_resource:manage") ? (
          <Dialog
            open={open}
            onOpenChange={(o) => {
              if (save.isPending) return
              if (o) {
                save.reset()
                setMode(speed.mode)
                setOwn(speedDraft(speed.mode === "own" ? speed.mbps : undefined))
              }
              setOpen(o)
            }}
          >
            <DialogTrigger asChild>
              <Button variant="outline" size="sm" aria-label="Change the network speed">Change</Button>
            </DialogTrigger>
            <DialogContent>
              <DialogHeader>
                <DialogTitle>Change the network speed</DialogTitle>
                <DialogDescription>For each network card of this server, in and out. It changes without a restart.</DialogDescription>
              </DialogHeader>
              <fieldset className="grid gap-3" disabled={save.isPending}>
                <legend className="sr-only">Network speed</legend>
                {choice("flavor", `As the flavor (${inBrackets(speed.flavorMbps)})`)}
                {choice("own", "Own speed")}
                {mode === "own" && (
                  <div className="grid gap-2 pl-6">
                    <Label htmlFor="own-speed">Speed</Label>
                    <NetworkSpeedInput id="own-speed" value={own} onChange={setOwn} />
                  </div>
                )}
                {choice("unlimited", "No limit")}
              </fieldset>
              {save.error && (
                <p role="alert" className="text-sm text-destructive-text">
                  {save.error.message}
                  {/* Only what the read after the refusal confirms. Saved is not in force: the setting may still wait for the sync. */}
                  {save.variables === null && save.error instanceof ApiError && save.error.status === 409 && !isFetching && !error && speed.mode !== "flavor"
                    ? <span className="block">The server's own setting is still saved.</span> : null}
                </p>
              )}
              <DialogFooter>
                <Button variant="outline" onClick={() => setOpen(false)} disabled={save.isPending}>Cancel</Button>
                <Button onClick={() => wanted !== undefined && save.mutate(wanted)} disabled={wanted === undefined || save.isPending}>
                  {save.isPending ? "Saving…" : "Save"}
                </Button>
              </DialogFooter>
            </DialogContent>
          </Dialog>
        ) : null}
      </CardHeader>
      <CardContent className="grid gap-3 text-sm">
        {speed ? (
          <>
            <dl className="grid gap-x-8 gap-y-3 sm:grid-cols-2 lg:grid-cols-3">
              <div>
                <dt className="text-eyebrow mb-1">In force now</dt>
                <dd>{inForce(speed)}</dd>
              </div>
              <div>
                <dt className="text-eyebrow mb-1">Comes from</dt>
                <dd>
                  {speed.mode === "unlimited" ? "No limit for this server"
                    : `${speed.mode === "own" ? "Set for this server" : "From the flavor"} (${inBrackets(speed.mbps)})`}
                </dd>
              </div>
              {speed.by || speed.at ? (
                <div>
                  <dt className="text-eyebrow mb-1">Set by</dt>
                  <dd className="break-words">{[speed.by, speed.at && fmtDateTime(speed.at)].filter(Boolean).join(", ")}</dd>
                </div>
              ) : null}
            </dl>
            {!speed.applied && <p role="status">Not on the server yet. The next sync sets it.</p>}
            <p className="text-xs text-muted-foreground">{machine ? "Set the speed on the flavor." : "For each network card, in and out."}</p>
          </>
        ) : (
          <p role="alert">
            Could not read the network speed: {error?.message}{" "}
            <Button variant="outline" size="sm" onClick={() => void refetch()}>Try again</Button>
          </p>
        )}
      </CardContent>
    </Card>
  )
}
