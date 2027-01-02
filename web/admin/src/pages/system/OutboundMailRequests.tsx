import { useState } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ApiError, apiFetch } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"
import { fmtDateTime } from "@/lib/format"

type MailRequest = {
  id: string; state: "ASKED" | "ALLOWED" | "REFUSED"; wanted: boolean; applied: boolean; open: boolean
  projectId: string; projectName: string; serviceId: string; serviceName: string; appName: string; domain: string
  serverId: string; uuid: string; publicIp: string; mailboxIp: string; hostName: string; pointer: string[]; note: string; askedAt: string
}
type HeldAddress = {
  id: string; ip: string; networkId: string; serviceId: string; serviceName: string; domain: string
  points: string; heldSince: string; clearSince?: string
}
type OutboundMail = { requests: MailRequest[]; held: HeldAddress[] }
type Step = { kind: "allow" | "refuse" | "back"; row: MailRequest } | { kind: "free"; row: HeldAddress }

const path = "/admin/outbound-mail"
const queryKey = ["outbound-mail"]
const stateLabel = { ASKED: "Waiting", ALLOWED: "Allowed", REFUSED: "Refused" }

function words(step: Step) {
  const { domain } = step.row
  switch (step.kind) {
    case "allow":
      return { title: `Allow ${domain} to send mail directly?`, button: "Allow",
        text: `First check that the reverse name of ${step.row.publicIp} is ${step.row.hostName}. The customer may then send mail from this address to everybody.` }
    case "refuse":
      return { title: `Refuse direct mail for ${domain}?`, button: "Refuse", text: "The customer can choose a relay in the settings of the app. Incoming mail goes on." }
    case "back":
      return { title: `Take back direct mail for ${domain}?`, button: "Take back",
        text: "New connections are closed. Mail then waits on the gateway for up to 5 days and is returned after that, unless the customer chooses a relay." }
    case "free":
      return { title: `Give ${step.row.ip} free?`, button: "Give free", text: `Mail sent to ${domain} would reach the next owner of this address.` }
  }
}

export function OutboundMailRequests() {
  const { data: me } = useAdminMe()
  const canManage = hasPermission(me?.permissions ?? [], "admin:service:manage")
  const client = useQueryClient()
  const list = useQuery({
    queryKey,
    queryFn: () => apiFetch<OutboundMail>(path),
    refetchInterval: (q) => q.state.data?.requests.some((r) => !r.applied) ? 5000 : false,
  })
  const [step, setStep] = useState<Step | null>(null)
  const [note, setNote] = useState("")
  const [notice, setNotice] = useState("")
  const [all, setAll] = useState(false)
  const save = useMutation({
    mutationFn: (s: Step): Promise<MailRequest | undefined> => s.kind === "free"
      ? apiFetch(`${path}/held/${encodeURIComponent(s.row.id)}`, { method: "DELETE" })
      : apiFetch(`${path}/${encodeURIComponent(s.row.id)}`, {
        method: "PUT", body: { state: s.kind === "allow" ? "ALLOWED" : "REFUSED", uuid: s.row.uuid, note: note.trim() },
      }),
    onSuccess: (saved) => {
      // Shown even when the list cannot be read again: a refusal may have left the port open.
      client.setQueryData<OutboundMail>(queryKey, (old) => old && { ...old, requests: old.requests.map((r) => r.id === saved?.id ? saved : r) })
      setStep(null)
    },
    onError: (e, s) => {
      if (!(e instanceof ApiError) || (e.status !== 404 && e.status !== 409)) return
      setStep(null)
      setNotice(e.status === 409 && s.kind !== "free"
        ? `The mail gateway of ${s.row.domain} is another server now. The list was read again. Check the request before you decide.`
        : `${s.kind === "free" ? s.row.ip : s.row.domain} is not in the list any more. The list was read again.`)
    },
    onSettled: () => client.invalidateQueries({ queryKey }),
  })
  const open = (next: Step) => {
    save.reset()
    setNote("")
    setNotice("")
    setStep(next)
  }

  const { requests = [], held = [] } = list.data ?? {}
  const shown = all ? requests : requests.filter((r) => r.wanted)
  const text = step && words(step)
  return (
    <>
      {list.error && <p role="alert">Could not read the requests for outgoing mail. {list.error.message} <Button variant="outline" onClick={() => void list.refetch()}>Try again</Button></p>}
      {notice && <p role="alert">{notice}</p>}
      {requests.length + held.length > 0 && (
        <Card>
          <CardHeader>
            <CardTitle><h2>Outgoing mail</h2></CardTitle>
            <CardDescription>Mail servers of customers that ask to send directly, over TCP port 25. Without your consent the port stays closed.</CardDescription>
          </CardHeader>
          <CardContent className="space-y-4">
            {shown.length > 0 && (
              <Table aria-label="Requests for outgoing mail">
                <TableHeader>
                  <TableRow>
                    <TableHead scope="col">State</TableHead>
                    <TableHead scope="col">Decision</TableHead>
                    <TableHead scope="col">Project</TableHead>
                    <TableHead scope="col">App</TableHead>
                    <TableHead scope="col">Domain</TableHead>
                    <TableHead scope="col">Server</TableHead>
                    <TableHead scope="col">Public address</TableHead>
                    <TableHead scope="col">Reverse name</TableHead>
                    <TableHead scope="col">Asked</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {shown.map((r) => (
                    <TableRow key={r.id}>
                      <TableCell className="min-w-48 whitespace-normal wrap-anywhere">
                        <Badge variant={r.state === "ASKED" ? "default" : "outline"}>{stateLabel[r.state]}</Badge>
                        {!r.wanted && <p>Uses a relay</p>}
                        {!r.applied && r.open && (r.state === "REFUSED" || !r.wanted) && <p className="text-warning-text">Port 25 is still open</p>}
                        {!r.applied && <p className="text-muted-foreground">Will be set when the server's host answers</p>}
                        {r.note && <p className="text-muted-foreground">Note: {r.note}</p>}
                      </TableCell>
                      <TableCell className="space-x-2">
                        {r.state !== "ALLOWED" && <Button size="sm" aria-label={`Allow ${r.domain}`} disabled={!canManage} onClick={() => open({ kind: "allow", row: r })}>Allow</Button>}
                        {r.state === "ASKED" && <Button size="sm" variant="outline" aria-label={`Refuse ${r.domain}`} disabled={!canManage} onClick={() => open({ kind: "refuse", row: r })}>Refuse</Button>}
                        {r.state === "ALLOWED" && <Button size="sm" variant="outline" aria-label={`Take back ${r.domain}`} disabled={!canManage} onClick={() => open({ kind: "back", row: r })}>Take back</Button>}
                      </TableCell>
                      <TableCell><Link className="underline underline-offset-4" to={`/clients/projects/${r.projectId}`}>{r.projectName || r.projectId}</Link></TableCell>
                      <TableCell>{r.appName}</TableCell>
                      <TableCell>{r.domain}</TableCell>
                      <TableCell>{r.serverId}<p className="text-muted-foreground">{r.serviceName || r.serviceId}</p></TableCell>
                      <TableCell>{r.publicIp}<p className="text-muted-foreground">Mailbox server: {r.mailboxIp}</p></TableCell>
                      <TableCell>Should be {r.hostName}<p className="text-muted-foreground">Last seen: {r.pointer.join(", ") || "none"}</p></TableCell>
                      <TableCell>{fmtDateTime(r.askedAt)}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
            {requests.some((r) => !r.wanted) && <Button variant="outline" size="sm" aria-expanded={all} onClick={() => setAll(!all)}>{all ? "Hide apps that use a relay" : "Show all"}</Button>}
            {held.length > 0 && (
              <section className="space-y-2">
                <h3 className="font-medium">Held addresses</h3>
                <p className="text-sm text-muted-foreground">Addresses of deleted mail servers. Each goes back to the pool when no DNS record has led to it for 24 hours.</p>
                <Table aria-label="Held addresses">
                  <TableHeader>
                    <TableRow>
                      <TableHead scope="col">Address</TableHead>
                      <TableHead scope="col">Network</TableHead>
                      <TableHead scope="col">Domain</TableHead>
                      <TableHead scope="col">Still leads there</TableHead>
                      <TableHead scope="col">Held since</TableHead>
                      <TableHead scope="col">Clear since</TableHead>
                      <TableHead scope="col">Action</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {held.map((a) => (
                      <TableRow key={a.id}>
                        <TableCell>{a.ip}</TableCell>
                        <TableCell>{a.networkId}<p className="text-muted-foreground">{a.serviceName || a.serviceId}</p></TableCell>
                        <TableCell>{a.domain}</TableCell>
                        <TableCell>{a.points === "no answer" ? "DNS did not answer" : a.points || (a.clearSince ? "Nothing" : "Not checked yet")}</TableCell>
                        <TableCell>{fmtDateTime(a.heldSince)}</TableCell>
                        <TableCell>{fmtDateTime(a.clearSince)}</TableCell>
                        <TableCell><Button size="sm" variant="outline" aria-label={`Give free ${a.ip}`} disabled={!canManage} onClick={() => open({ kind: "free", row: a })}>Give free</Button></TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </section>
            )}
          </CardContent>
        </Card>
      )}
      {step && text && (
        <Dialog open onOpenChange={(shown) => { if (!shown && !save.isPending) setStep(null) }}>
          <DialogContent>
            <form className="grid gap-4" onSubmit={(e) => { e.preventDefault(); if (!save.isPending) save.mutate(step) }}>
              <DialogHeader>
                <DialogTitle className="wrap-anywhere">{text.title}</DialogTitle>
                <DialogDescription className="wrap-anywhere">{text.text}</DialogDescription>
              </DialogHeader>
              {step.kind !== "free" && (
                <div className="grid gap-2">
                  <Label htmlFor="outbound-mail-note">The customer sees this note</Label>
                  <Input id="outbound-mail-note" placeholder="Optional" maxLength={300} value={note} onChange={(e) => setNote(e.target.value)} />
                </div>
              )}
              {save.error && <p role="alert" className="text-destructive-text">{save.error.message}</p>}
              <DialogFooter>
                <Button type="button" variant="outline" disabled={save.isPending} onClick={() => setStep(null)}>Cancel</Button>
                <Button type="submit" disabled={!canManage || save.isPending}>{text.button}</Button>
              </DialogFooter>
            </form>
          </DialogContent>
        </Dialog>
      )}
    </>
  )
}
