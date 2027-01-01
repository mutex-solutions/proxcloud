// MetalHosts.tsx: the tab New nodes of the physical servers page. It leads a new server to an open Proxmox node
// (docs/metal-hosts.md). The calls join, test, open and stop belong to the installer host and have no button here.
import { useId, useMemo, useState, type ComponentProps } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { StatusBadge } from "@/components/status-badge"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { apiFetch } from "@/lib/api"
import { fmtBytes, fmtDateTime } from "@/lib/format"
import { cn } from "@/lib/utils"
import { CopyBlock, ErrorNote } from "@/pages/setup/common"
import { base, field, readAll, type Fact, type Step } from "./metalApi"
import { Facts } from "./metalCommon"

type State = "checking" | "checked" | "installing" | "installed" | "joining" | "testing" | "tested" | "open" | "stopped" | "cancelled"
type Disk = { name: string; serial: string; size_bytes: number }
type Found = { check: number; at: string; hardware: { Manufacturer: string; Model: string; BIOSVersion: string; CPU: string; Sockets: number }; macs: string[]; disks: Disk[] }
type Host = {
  id: string; node: string; address: string; serial: string; data_mac: string; system_id: string; bmc_address: string
  state: State; closed: boolean; step?: string; waiting_for?: string; reason?: string; root_disk?: string
  approved_by?: string; approved_at?: string; installed_at?: string; joined_at?: string; opened_at?: string; created_at: string; created_by: string
  found?: Found; test?: { state: string; step?: string; message?: string; left?: string[] }
}

// dot is a status of StatusBadge with the right color.
const states: Record<State, { label: string; dot: string; waits?: string }> = {
  checking: { label: "Checking the hardware", dot: "pending" },
  checked: { label: "Waiting for your approval", dot: "pending", waits: "Your approval" },
  installing: { label: "Installing Proxmox VE", dot: "pending" },
  installed: { label: "Installed", dot: "pending", waits: "The installer host" },
  joining: { label: "Joining the cluster", dot: "pending", waits: "The installer host" },
  testing: { label: "Testing", dot: "pending", waits: "The end of the test" },
  tested: { label: "Tested", dot: "pending", waits: "The installer host" },
  open: { label: "Open", dot: "active" },
  stopped: { label: "Stopped", dot: "failed" },
  cancelled: { label: "Cancelled", dot: "cancelled" },
}
const way: [State, string][] = [
  ["checking", "Check the hardware"], ["checked", "Your approval"], ["installing", "Install Proxmox VE"], ["installed", "Wait for the installer host"],
  ["joining", "Join the cluster"], ["testing", "Test with one virtual server"], ["tested", "Open for customers' servers"],
]
const quiet: State[] = ["checked", "open", "stopped", "cancelled"] // nothing changes there without the operator
const busy: State[] = ["checking", "installing", "joining", "testing"] // the API refuses a cancel

const State = ({ h }: { h: Host }) => {
  const s = states[h.state] ?? { label: h.state, dot: h.state }
  return <StatusBadge status={s.dot} label={s.label} />
}

// stoppedAt is the step of the way that a stopped server did not finish.
function stoppedAt(h: Host): State {
  if (!h.installed_at) return h.approved_at ? "installing" : "checking"
  if (!h.test) return "joining"
  return h.test.state === "passed" ? "tested" : "testing"
}

const columns: ColumnDef<Host, any>[] = [
  { id: "node", accessorFn: (h) => h.node, header: sortableHeader("Node"), cell: ({ getValue }) => <span className="font-medium">{getValue()}</span> },
  { id: "address", accessorFn: (h) => h.address, header: "Address", cell: ({ getValue }) => <span className="font-mono text-xs">{getValue()}</span> },
  { id: "serial", accessorFn: (h) => h.serial, header: "Serial", cell: ({ getValue }) => <span className="font-mono text-xs">{getValue()}</span> },
  { id: "state", accessorFn: (h) => states[h.state]?.label ?? h.state, header: sortableHeader("State"), cell: ({ row: { original: h } }) => <State h={h} /> },
  {
    id: "waits", accessorFn: (h) => h.state === "stopped" ? h.reason : h.waiting_for || states[h.state]?.waits, header: "Waits for",
    cell: ({ getValue }) => <span className="inline-block max-w-md whitespace-normal first-letter:uppercase">{getValue() || "—"}</span>,
  },
]

function Field({ label, hint, ...input }: { label: string; hint: string } & ComponentProps<typeof Input>) {
  const id = useId()
  return (
    <div className={`${field} content-start`}>
      <Label htmlFor={id}>{label}</Label>
      <Input id={id} required autoComplete="off" spellCheck={false} aria-describedby={`${id}-hint`} {...input} />
      <p id={`${id}-hint`} className="text-xs text-muted-foreground">{hint}</p>
    </div>
  )
}

const names = ["node", "serial", "address", "data_mac", "bmc_address", "system_id", "bmc_username", "bmc_password"]
const add = (site: { cidr: string; domain: string }): Step => ({
  title: "Add a new server",
  text: "The server must be switched off: the portal never switches off a server that it finds running. It must be new: not a member of a cluster and not a rental server. This starts a check that erases nothing.",
  action: "Check the server",
  fields: (
    <div className="grid gap-4 sm:grid-cols-2">
      <Field name="node" label="Node name" placeholder="pve4" hint={`A new name. The server becomes <name>.${site.domain}.`}
        pattern="(?![0-9]+$)[a-z0-9]([a-z0-9\-]{0,61}[a-z0-9])?" title="1 to 63 lowercase letters, digits and hyphens, not digits alone" />
      <Field name="address" label="Management address" placeholder="198.51.100.14" hint={`A free IPv4 address in ${site.cidr}.`} />
      <Field name="serial" label="Chassis serial" placeholder="ABC1234" hint="On the label of the server, or in its BMC."
        pattern="[A-Za-z0-9][A-Za-z0-9_.:\-]{0,127}" title="Letters, digits and _ . : -" />
      <Field name="data_mac" label="MAC address" placeholder="3c:ec:ef:00:00:01" hint="Of the network card that will carry the management address."
        pattern="([0-9A-Fa-f]{2}[:\-]){5}[0-9A-Fa-f]{2}" title="Six pairs of hexadecimal digits" />
      <Field name="bmc_address" label="BMC address" type="url" placeholder="https://192.0.2.7" hint="The https address of the management controller."
        pattern="https://.+" title="An https address" />
      <Field name="system_id" label="Redfish system ID" placeholder="1" hint="Last part of the entry under /redfish/v1/Systems in the BMC: often 1, on Dell System.Embedded.1."
        pattern="[A-Za-z0-9][A-Za-z0-9_.:\-]{0,127}" title="Letters, digits and _ . : -" />
      <Field name="bmc_username" label="BMC user name" placeholder="root" hint="May switch power and use virtual media." />
      <Field name="bmc_password" label="BMC password" type="password" autoComplete="new-password" hint="Stored encrypted, never shown, and deleted after the installation." />
    </div>
  ),
  request: (v) => ({ path: "/hosts", body: Object.fromEntries(names.map((n) => [n, v(n)])) }),
})

function Way({ h }: { h: Host }) {
  const stopped = h.state === "stopped"
  const now = h.state === "open" ? way.length : way.findIndex(([s]) => s === (stopped ? stoppedAt(h) : h.state))
  return (
    <ol aria-label="Progress" className="grid gap-1.5">
      {way.map(([state, label], i) => (
        <li key={state} aria-current={i === now ? "step" : undefined} className="flex min-w-0 items-center gap-2">
          <span aria-hidden="true" className={cn("status-dot shrink-0", i < now ? "status-dot-ok" : i > now ? "status-dot-muted" : stopped ? "status-dot-error" : "status-dot-warn")} />
          <span className={i === now ? "font-medium" : "text-muted-foreground"}>{label}</span>
          {i <= now && <span className="text-xs text-muted-foreground">{i < now ? "Done" : stopped ? "Stopped here" : "Now"}</span>}
        </li>
      ))}
    </ol>
  )
}

// Approval is mounted again for each check, so that nothing chosen or typed for an older one is sent.
function Approval({ h, found, pending, send }: { h: Host; found: Found; pending: boolean; send: (body: object) => void }) {
  const [disk, setDisk] = useState("")
  const [typed, setTyped] = useState("")
  const ready = !!disk && typed.trim() === h.serial && !pending
  return (
    <form aria-label="Approval" className="grid min-w-0 gap-4 border p-4" onSubmit={(e) => {
      e.preventDefault()
      if (ready) send({ serial: typed.trim(), root_disk: disk, check: found.check })
    }}>
      <p>
        Proxmox VE is installed on this disk. <strong>Everything on it is lost.</strong> The portal cannot see what is on the disks: check that no disk holds data or
        comes from an old Proxmox or Ceph server. The installer can also rename an old Proxmox volume group on another disk. After this the server installs, joins and opens by itself.
      </p>
      <fieldset className="grid min-w-0 gap-2">
        <legend className="mb-2 font-medium">System disk</legend>
        {found.disks.map((d) => (
          <label key={d.serial} className="flex min-w-0 items-start gap-2">
            <input type="radio" name="root_disk" className="mt-1 accent-primary" checked={disk === d.serial} onChange={() => setDisk(d.serial)} />
            <span className="min-w-0 break-words"><span className="font-mono">{d.serial}</span>, {fmtBytes(d.size_bytes)} <span className="text-muted-foreground">({d.name})</span></span>
          </label>
        ))}
      </fieldset>
      <Label className={field}>Type the serial of the server
        <Input value={typed} onChange={(e) => setTyped(e.target.value)} autoComplete="off" spellCheck={false} className="font-mono" />
      </Label>
      <Button type="submit" variant="destructive" className="justify-self-start" disabled={!ready}>Erase the disk and install</Button>
    </form>
  )
}

function HostDialog({ h, close }: { h: Host; close: () => void }) {
  const qc = useQueryClient()
  const act = useMutation({
    mutationFn: ({ action, body }: { action: string; body?: object }) => apiFetch(`${base}/hosts/${h.id}/${action}`, { method: "POST", body }),
    onSuccess: () => toast.success("Request accepted"),
    onSettled: () => qc.invalidateQueries({ queryKey: ["metal"] }), // also after a refusal: the page then shows why
  })
  const f = h.found, hw = f?.hardware
  const fact = (name: string, value?: string | false): Fact[] => value ? [[name, value]] : []
  return (
    <Dialog open onOpenChange={(o) => !o && close()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto text-sm sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle>{h.node}</DialogTitle>
          <DialogDescription>New Proxmox node, serial {h.serial}</DialogDescription>
        </DialogHeader>
        <div role="status" className="grid gap-1">
          <State h={h} />
          {h.waiting_for && <p className="text-muted-foreground">Waits for: {h.waiting_for}</p>}
        </div>
        {h.state !== "cancelled" && <Way h={h} />}
        {h.reason && (
          <Alert variant={h.state === "stopped" ? "destructive" : "default"}>
            <AlertTitle>{h.state === "stopped" ? "Why it stopped" : "Note"}</AlertTitle>
            <AlertDescription className="min-w-0 break-words whitespace-pre-line">{h.reason}</AlertDescription>
          </Alert>
        )}
        <ErrorNote title="Not done" error={act.error} />
        {h.state === "installed" && (
          <div className="grid min-w-0 gap-2">
            <p>Waiting for the installer host. Without the timer run <code>make servers</code> there, in the folder <code>installer</code> and with your inventory:</p>
            <CopyBlock text="make servers INVENTORY=inventory/mysite" label="command for the installer host" />
          </div>
        )}
        {h.state === "checked" && f && <Approval key={f.check} h={h} found={f} pending={act.isPending} send={(body) => act.mutate({ action: "install", body })} />}
        {h.state === "stopped" && (
          <div className="grid justify-items-start gap-2">
            <p>{h.installed_at
              ? "Remove the cause, then try again. This goes on with the join, erases nothing, and waits for the installer host."
              : "Remove the cause and switch the server off, then try again. This checks the server again, erases nothing, and then asks for your approval."}</p>
            <Button disabled={act.isPending} onClick={() => act.mutate({ action: "retry" })}>Try again</Button>
          </div>
        )}
        <Facts rows={[
          ["Address", h.address], ["MAC address", h.data_mac], ["Redfish system ID", h.system_id],
          ...fact("BMC address", h.bmc_address),
          ...fact("Portal step", h.step?.replace(/^host_/, "").replace(/_/g, " ")),
          ...fact("New servers and volumes", h.closed ? "Kept off this node until it is open" : h.state === "open" && "Allowed on this node"),
          ...fact("Hardware", hw && [hw.Manufacturer, hw.Model].filter(Boolean).join(" ")),
          ...fact("Processor", hw?.CPU && `${hw.Sockets > 1 ? `${hw.Sockets} × ` : ""}${hw.CPU}`),
          ...fact("BIOS", hw?.BIOSVersion),
          ...fact("MAC addresses found", f?.macs?.join(", ")),
          ...fact("Checked", f && fmtDateTime(f.at)),
          ...fact("System disk", h.root_disk),
          ...fact("Approved", h.approved_at && `${fmtDateTime(h.approved_at)} by ${h.approved_by}`),
          ...fact("Installed", h.installed_at && fmtDateTime(h.installed_at)),
          ...fact("Joined", h.joined_at && fmtDateTime(h.joined_at)),
          ...fact("Opened", h.opened_at && fmtDateTime(h.opened_at)),
          ["Added", `${fmtDateTime(h.created_at)} by ${h.created_by}`],
          ...fact("Test", h.test && `${h.test.state}${h.test.step ? `, step ${h.test.step.replace(/_/g, " ")}` : ""}${h.test.message ? `. ${h.test.message}` : ""}`),
          ...fact("Left by the test", h.test?.left?.join("; ")),
        ]} />
        {f && h.state !== "checked" && (
          <Table aria-label="Disks">
            <TableHeader><TableRow><TableHead>Disk</TableHead><TableHead>Serial</TableHead><TableHead>Size</TableHead></TableRow></TableHeader>
            <TableBody>
              {f.disks.map((d) => <TableRow key={d.serial}><TableCell>{d.name}</TableCell><TableCell className="font-mono text-xs">{d.serial}</TableCell><TableCell>{fmtBytes(d.size_bytes)}</TableCell></TableRow>)}
            </TableBody>
          </Table>
        )}
        {h.state !== "cancelled" && !busy.includes(h.state) && (
          <div className="grid justify-items-start gap-2 border-t pt-4">
            <p className="text-muted-foreground">Cancel forgets this server, so that it can be added again. It is refused while the node is in the cluster: take it out with <code>make remove-node</code> first. The power of the server is not touched.</p>
            <Button variant="outline" disabled={act.isPending} onClick={() => act.mutate({ action: "cancel" })}>Cancel this server</Button>
          </div>
        )}
      </DialogContent>
    </Dialog>
  )
}

export function MetalHosts({ site, open }: { site: { cidr: string; domain: string }; open: (s: Step) => void }) {
  const why = useId()
  const list = useQuery({
    queryKey: ["metal", "/hosts"], queryFn: () => readAll<Host>("/hosts"),
    refetchInterval: (q) => q.state.data?.some((h) => !quiet.includes(h.state)) ? 5_000 : false,
  })
  const [cancelled, setCancelled] = useState(false)
  const [shown, setShown] = useState("")
  const rows = useMemo(() => list.data?.filter((h) => cancelled || h.state !== "cancelled"), [list.data, cancelled])
  const active = list.data?.find((h) => h.state !== "open" && h.state !== "cancelled")
  const host = list.data?.find((h) => h.id === shown)
  return (
    <>
      <DataTable columns={columns} data={rows} isLoading={list.isLoading} error={list.error} getRowId={(h) => h.id}
        onRowClick={(h) => setShown(h.id)} getRowLabel={(h) => h.node} searchPlaceholder="Search new nodes…"
        empty="No new nodes. A server that you add here is installed with Proxmox VE and joins the cluster."
        toolbar={<>
          <Button size="sm" disabled={!list.data || !!active} aria-describedby={active && why} onClick={() => open(add(site))}>Add a server</Button>
          {active && <span id={why} className="text-sm text-muted-foreground">One server at a time: {active.node} must be open or cancelled first.</span>}
          {list.data?.some((h) => h.state === "cancelled") && (
            <Label className="font-normal"><Checkbox checked={cancelled} onCheckedChange={(c) => setCancelled(c === true)} />Show cancelled</Label>
          )}
        </>} />
      {host && <HostDialog key={host.id} h={host} close={() => setShown("")} />}
    </>
  )
}
