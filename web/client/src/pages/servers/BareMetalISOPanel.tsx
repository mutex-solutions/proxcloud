// The installation from the customer's own unattended ISO: what its answer file needs, the ISO itself, and the word that
// the installer is done. The portal has no console, so these are all the customer and the server have to talk with.
import { useState, type FormEvent } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { DetailItem, DetailList } from "@/components/detail-list"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  Select, SelectContent, SelectItem, SelectTrigger, SelectValue,
} from "@/components/ui/select"
import { apiFetch } from "@/lib/api"
import { bareMetalKey, bareMetalPath, useBareMetalISO, type BareMetalServer } from "@/lib/baremetal"
import { isMediaChecksum, useCustomerMedia, useMediaCapabilities } from "@/lib/customer-media"
import { fmtDateTime } from "@/lib/format"

const URL_SOURCE = "__url__"

export function BareMetalISOPanel({ pid, server }: { pid: string; server: BareMetalServer }) {
  const info = useBareMetalISO(pid, server)
  const i = info.data
  const waiting = server.step === "waiting_for_iso"
  if (!i) {
    return info.isError
      ? <p role="alert" className="mb-5 text-sm text-destructive-text">The installation values cannot be read: {info.error.message}</p>
      : <p role="status" className="mb-5">Loading…</p>
  }
  return (
    <section className="mb-5 grid gap-4 border border-border p-4 text-sm" aria-label="Install from your ISO">
      <h2 className="font-medium">Install from your ISO</h2>
      {i.deadline && (
        <p>
          {waiting
            ? <>Send the ISO before <strong>{fmtDateTime(i.deadline)}</strong>, or the order is returned.</>
            : <>The installer has until <strong>{fmtDateTime(i.deadline)}</strong> to finish, or the installation fails.</>}
        </p>
      )}
      <p className="text-muted-foreground">
        Set this static address in the answer file, on the network card that has a link. The network has no DHCP. Put your SSH key into the installed system.
      </p>
      <DetailList>
        <DetailItem label="Address" mono copy={i.ip}>{i.ip}</DetailItem>
        <DetailItem label="Prefix" mono>/{i.cidr.split("/")[1]} ({i.cidr})</DetailItem>
        <DetailItem label="Gateway" mono copy={i.gateway}>{i.gateway}</DetailItem>
        <DetailItem label="DNS" mono>{i.dns?.join(", ") || "—"}</DetailItem>
        <DetailItem label="MTU" mono>{i.mtu}</DetailItem>
        <DetailItem label="Finish URL" mono copy={i.finishUrl}>{i.finishUrl}</DetailItem>
      </DetailList>
      <p className="text-muted-foreground">
        As its last action the installer writes everything to disk, sends a POST to the finish URL and then waits. It must not reboot or switch off. The URL is for this server only, so keep it private.
      </p>
      {waiting && <SendISO pid={pid} server={server} serviceId={i.serviceId} />}
      {server.step === "running_installer" && <Finished pid={pid} server={server} />}
    </section>
  )
}

function SendISO({ pid, server, serviceId }: { pid: string; server: BareMetalServer; serviceId: string }) {
  const qc = useQueryClient()
  const caps = useMediaCapabilities(pid, serviceId)
  const library = useCustomerMedia(pid, serviceId)
  // Only a browser upload leaves the copy that a physical server can be installed from.
  const uploads = (library.data ?? []).filter((m) => !m.catalog && m.source === "upload" && m.state === "ready")
  const byURL = caps.data?.importEnabled !== false
  const [picked, setPicked] = useState("")
  const [url, setUrl] = useState("")
  const [sha256, setSha256] = useState("")
  const source = picked || (byURL ? URL_SOURCE : "")
  const ready = source === URL_SOURCE ? /^https?:\/\/\S+$/i.test(url.trim()) && isMediaChecksum(sha256.trim()) : !!source
  const send = useMutation({
    mutationFn: () => apiFetch(`${bareMetalPath(pid, server.id)}/iso`, {
      body: source === URL_SOURCE ? { url: url.trim(), sha256: sha256.trim() } : { mediaId: source },
    }),
    onSuccess: () => toast.success("The installation starts"),
    onSettled: () => qc.invalidateQueries({ queryKey: bareMetalKey(pid) }),
  })
  const submit = (e: FormEvent) => {
    e.preventDefault()
    if (ready && !send.isPending) send.mutate()
  }
  return (
    <form className="grid max-w-xl gap-3" onSubmit={submit}>
      <div className="grid gap-2">
        <Label htmlFor="metal-iso-source">ISO</Label>
        <Select value={source} onValueChange={setPicked}>
          <SelectTrigger id="metal-iso-source" className="w-full"><SelectValue placeholder="Choose one" /></SelectTrigger>
          <SelectContent>
            {byURL && <SelectItem value={URL_SOURCE}>Download from a URL</SelectItem>}
            {uploads.map((m) => <SelectItem key={m.id} value={m.id}>{m.name} (your library)</SelectItem>)}
          </SelectContent>
        </Select>
        <p className="text-xs text-muted-foreground">
          An <Link className="underline underline-offset-4" to={`/p/${pid}/iso-media`}>upload to your ISO library</Link> can be used for 24 hours.
        </p>
      </div>
      {source === URL_SOURCE && (
        <>
          <div className="grid gap-2">
            <Label htmlFor="metal-iso-url">ISO URL</Label>
            <Input id="metal-iso-url" autoComplete="off" spellCheck={false} placeholder="https://…/my.iso" value={url} onChange={(e) => setUrl(e.target.value)} />
          </div>
          <div className="grid gap-2">
            <Label htmlFor="metal-iso-sha">SHA-256</Label>
            <Input id="metal-iso-sha" autoComplete="off" spellCheck={false} className="font-mono" value={sha256} onChange={(e) => setSha256(e.target.value)} />
          </div>
        </>
      )}
      <p className="text-xs text-muted-foreground">This server takes one ISO. To try another one, return the server and order again.</p>
      {send.isError && <p role="alert" className="text-destructive-text">{send.error.message}</p>}
      <div>
        <Button type="submit" disabled={!ready || send.isPending}>{send.isPending ? "Sending… this can take many minutes" : "Send ISO"}</Button>
      </div>
    </form>
  )
}

// For an installer that cannot call the finish URL. The power is cut right after, so it asks first.
function Finished({ pid, server }: { pid: string; server: BareMetalServer }) {
  const qc = useQueryClient()
  const [asking, setAsking] = useState(false)
  const done = useMutation({
    mutationFn: () => apiFetch(`${bareMetalPath(pid, server.id)}/installed`, { method: "POST" }),
    onError: (e: Error) => toast.error(e.message),
    onSettled: () => qc.invalidateQueries({ queryKey: bareMetalKey(pid) }),
  })
  return (
    <div className="grid justify-items-start gap-2">
      <p className="text-muted-foreground">If your installer cannot call the finish URL, say so here when you know that it is done.</p>
      <Button disabled={done.isPending || done.isSuccess} onClick={() => setAsking(true)}>Installation finished</Button>
      <Dialog open={asking} onOpenChange={setAsking}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Installation finished</DialogTitle>
            <DialogDescription>
              The power is cut now, the ISO is taken out and the server starts from its disk. An installer that is still writing leaves a broken system.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setAsking(false)}>Cancel</Button>
            <Button onClick={() => { done.mutate(); setAsking(false) }}>It is finished</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
