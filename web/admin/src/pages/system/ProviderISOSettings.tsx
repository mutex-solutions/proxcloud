import { useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { apiFetch } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"
import { CheckRows } from "@/pages/setup/common"
import { readProvider, type PVEAuthResult } from "@/pages/setup/shared"
import type { CloudProvider } from "./CloudProvidersPage"
import { saveProvider } from "./proxmoxForm"

type Media = NonNullable<NonNullable<CloudProvider["config"]>["media"]>
type NumberKey = "stagingGiB" | "maxGiB" | "maxPerProject" | "urlMaxHours"

const NUMBERS: { key: NumberKey; label: string; standard?: number; max: number; help: string }[] = [
  { key: "stagingGiB", label: "Staging budget (GiB)", max: 1 << 20, help: "Space on the API's staging volume for all uploads and downloads together. Required." },
  { key: "maxGiB", label: "Largest ISO (GiB)", standard: 8, max: 1 << 20, help: "Also reserved for a download that is compressed or states no size." },
  { key: "maxPerProject", label: "ISO files per project", standard: 10, max: 10000, help: "Counted over all providers." },
  { key: "urlMaxHours", label: "URL import limit (hours)", standard: 6, max: 168, help: "A slower download is stopped." },
]
const PROFILES = [["bios", "BIOS"], ["uefi", "UEFI"], ["windows11", "Windows 11 (UEFI and TPM 2.0)"]] as const

// The settings of config.media and the read-only checks of the saved provider. It makes no storage and turns no offer on:
// that switch is on the tab New resources.
export function ProviderISOSettings({ id, provider, onOffers }: { id: string; provider: CloudProvider; onOffers: () => void }) {
  const qc = useQueryClient()
  const { data: me } = useAdminMe()
  const canManage = hasPermission(me?.permissions ?? [], "admin:service:manage")
  const stored = provider.config?.media ?? {}
  const [edits, setEdits] = useState<Partial<Media>>({})
  const [numbers, setNumbers] = useState<Partial<Record<NumberKey, string>>>({})
  const [fence, setFence] = useState("")
  const media: Media = { ...stored, ...edits }
  const profiles = media.profiles ?? ["bios"]
  const numberOf = (key: NumberKey) => numbers[key] ?? (stored[key] ? String(stored[key]) : "")
  const valid = NUMBERS.every(({ key, max }) => {
    const v = numberOf(key)
    return v === "" || (/^\d+$/.test(v) && Number(v) >= 1 && Number(v) <= max)
  })
  const dirty = Object.keys(edits).length + Object.keys(numbers).length > 0 || fence !== ""

  const check = useMutation({
    mutationFn: () => apiFetch<PVEAuthResult>(`/admin/service/proxmox/auth?checks=all&externalServiceId=${encodeURIComponent(id)}`, { method: "POST", body: {} }),
  })
  const save = useMutation({
    mutationFn: async () => {
      // The route replaces the block, so it is built on what is stored now. A blank number goes back to its default.
      const now = (await readProvider(id)).config?.media as Media | undefined
      const typed = Object.fromEntries(Object.entries(numbers).map(([key, v]) => [key, Number(v)]))
      return saveProvider<CloudProvider | undefined>(`/admin/service/${id}`, {
        method: "PUT",
        body: { config: { media: { ...now, ...edits, ...typed } }, ...(fence ? { secret: { mediaCAPITokenSecret: fence } } : {}) },
      })
    },
    onSuccess: (saved) => {
      if (saved?.id === id) qc.setQueryData<CloudProvider>(["admin-get", `/admin/service/${id}`], (old) => ({ ...old, ...saved }))
      void qc.invalidateQueries({ queryKey: ["admin-get", `/admin/service/${id}`] })
      setEdits({})
      setNumbers({})
      setFence("")
      check.reset()
      toast.success("Saved")
    },
  })
  const setProfile = (name: string, on: boolean) => setEdits({
    ...edits,
    profiles: PROFILES.map(([p]) => p).filter((p) => (p === name ? on : profiles.includes(p))),
    ...(name === "windows11" ? { windows11: on } : {}),
  })
  const has = (name: string) => profiles.includes(name) && (name !== "windows11" || media.windows11 === true)
  const rows = check.data?.checks?.filter((c) => c.id.startsWith("media-"))

  return (
    <Card>
      <CardHeader>
        <CardTitle>Customer ISO settings</CardTitle>
      </CardHeader>
      <CardContent className="grid gap-4 text-sm">
        <p className="text-muted-foreground">
          Name a storage that you made for customer ISOs only. ProxCloud does not make it here, and saving does not offer anything to customers: that is a switch of its own under{" "}
          <button type="button" className="font-medium underline" onClick={onOffers}>New resources</button>.
        </p>
        <fieldset className="grid min-w-0 gap-4" disabled={!canManage || save.isPending}>
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="grid content-start gap-2">
              <Label htmlFor="iso-storage">ISO storage ID</Label>
              <Input id="iso-storage" value={media.storage ?? ""} placeholder="pc-media" onChange={(e) => setEdits({ ...edits, storage: e.target.value.trim() })} aria-describedby="iso-storage-help" />
              <p id="iso-storage-help" className="text-xs text-muted-foreground">ISO content only, with a directory of its own: a directory on one node, NFS or CephFS.</p>
            </div>
            {NUMBERS.map(({ key, label, standard, max, help }) => (
              <div key={key} className="grid content-start gap-2">
                <Label htmlFor={`iso-${key}`}>{label}</Label>
                <Input id={`iso-${key}`} type="number" min={1} max={max} step={1} value={numberOf(key)} placeholder={standard ? `${standard} (default)` : ""}
                  onChange={(e) => setNumbers({ ...numbers, [key]: e.target.value })} aria-describedby={`iso-${key}-help`} />
                <p id={`iso-${key}-help`} className="text-xs text-muted-foreground">{help}</p>
              </div>
            ))}
            <div className="grid content-start gap-2">
              <Label htmlFor="iso-fence">Kubernetes token secret</Label>
              <Input id="iso-fence" type="password" autoComplete="new-password" value={fence} placeholder="Leave blank to keep the saved one" onChange={(e) => setFence(e.target.value.trim())} aria-describedby="iso-fence-help" />
              <p id="iso-fence-help" className="text-xs text-muted-foreground">The secret of <code>capmox@pve!capi</code>, to prove that this token cannot see the storage. It is stored encrypted and never shown.</p>
            </div>
          </div>
          <div className="grid gap-3">
            {([["url", "Import from a URL"], ["upload", "Upload in the browser"]] as const).map(([key, label]) => (
              <div key={key} className="flex items-center gap-3">
                <Switch id={`iso-${key}`} checked={media[key] !== false} onCheckedChange={(on) => setEdits({ ...edits, [key]: on })} />
                <Label htmlFor={`iso-${key}`}>{label}</Label>
              </div>
            ))}
          </div>
          <div className="grid gap-3">
            <p className="text-muted-foreground">Hardware customers may choose. A profile appears to them only where it is qualified for the Proxmox build of a node.</p>
            {PROFILES.map(([name, label]) => (
              <div key={name} className="flex items-center gap-3">
                <Switch id={`iso-profile-${name}`} checked={has(name)} onCheckedChange={(on) => setProfile(name, on)} />
                <Label htmlFor={`iso-profile-${name}`}>{label}</Label>
              </div>
            ))}
          </div>
        </fieldset>
        {stored.offered === true && dirty && <p>Saving a change here turns the customer ISO offer off. Turn it on again to repeat its checks.</p>}
        {!valid && <p role="alert" className="text-destructive">Enter whole numbers within the limits, or leave a field blank.</p>}
        {save.error && <p role="alert" className="text-destructive">{save.error.message}</p>}
        {canManage && (
          <div className="flex flex-wrap items-center gap-3">
            <Button disabled={!dirty || !valid || save.isPending} onClick={() => save.mutate()}>{save.isPending ? "Saving…" : "Save ISO settings"}</Button>
            <Button variant="outline" disabled={dirty || !stored.storage || check.isPending || save.isPending} onClick={() => check.mutate()}>{check.isPending ? "Checking…" : "Check ISO setup"}</Button>
            <span className="text-xs text-muted-foreground">The check reads the saved settings and changes nothing.</span>
          </div>
        )}
        {check.error && <p role="alert" className="text-destructive">{check.error.message}</p>}
        {check.data && <CheckRows checks={rows?.length ? rows : check.data.checks?.filter((c) => c.status === "fail")} />}
      </CardContent>
    </Card>
  )
}
