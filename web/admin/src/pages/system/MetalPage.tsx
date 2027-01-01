import { useMemo, useState, type ReactNode } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQuery, useQueryClient, type Query } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { PageHeader } from "@/components/layout/PageHeader"
import { StatusBadge } from "@/components/status-badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { Textarea } from "@/components/ui/textarea"
import { ApiError, apiFetch, apiFetchEnvelope, type Envelope, type ReqOpts } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"
import { fmtDateTime } from "@/lib/format"
import { useAdminList, useTabParam } from "@/lib/hooks"
import { CopyBlock, ErrorNote } from "@/pages/setup/common"
import { fetchText } from "@/pages/setup/shared"

// The operator side of physical servers. The API is the one of /admin-api/v1/metal (docs/metal-a.md, docs/metal-delivery.md).
type Identity = {
  site: string; serial: string; system_id: string; data_mac: string; disk_serials: string[]
  switch: string; switch_port: string; wire_vlan: number; proxmox_node: string
}
type Machine = {
  id: string; identity: Identity; qualification_ref: string; enrolled_at: string
  class?: string; node_uuid?: string; root_disk?: string; stock_state: string; stock_reason?: string
}
type Maintenance = { step: string; since: string; ended_at?: string; waiting_for?: string; reason?: string }
type Lease = {
  id: string; project_id: string; machine_id: string; generation: number; revision: number
  state: string; assignment_mode: "dedicated" | "rental"; created_at: string
}
type Receipt = {
  revision: number; state: string; action: string; evidence_ref: string; recorded_at: string; recorded_by: string
  ironic?: { outcome: string }; delivery?: { step: string; phase: string; outcome: string; node_uuid: string }
}
type Port = { stage_wanted: string; stage_seen: string; verified: boolean; fault?: string; check_error?: string; checked_at?: string; network_down?: boolean }
type Qualification = { node: string; evidence_ref: string; qualified_at: string; qualified_by: string; ended?: string }
type Limit = { project_id: string; max_machines: number; rentals: number; iso: boolean }
// The site file as it is, without the login of the engine.
type Site = {
  site: string; serviceId: string
  wire: { bridge: string; mtu: number; portTemplate: string; portStorage: string }
  engine?: { url: string }
  rental?: {
    service: { bridge: string; cidr: string; gateway: string; agentFirst: string; agentLast: string; allow: string[]; conductorCidr: string }
    dns: string[]
    images: { slug: string; name: string }[]
    classes: { slug: string; name: string; vcpus: number; ramMb: number; diskGb: number }[]
  }
}
// One change: its form, and the request that the form makes.
type Step = {
  title: string; text?: string; action: string; danger?: boolean; fields?: ReactNode
  request: (value: (name: string) => string) => ReqOpts & { path: string }
}

const base = "/admin/metal"
const field = "grid min-w-0 gap-2"
const selectClass = "h-9 w-full min-w-0 border border-input bg-background px-2 text-sm focus-visible:outline-ring"
const notFound = (e: unknown) => e instanceof ApiError && e.status === 404

async function readAll<T>(path: string): Promise<T[]> {
  const rows: T[] = []
  for (let marker = ""; ;) {
    const page: Envelope<T[]> & { next_marker?: string } =
      await apiFetchEnvelope<T[]>(`${base}${path}?limit=500${marker && `&marker=${encodeURIComponent(marker)}`}`)
    rows.push(...(page.data ?? []))
    if (!page.next_marker) return rows
    marker = page.next_marker
  }
}

const useRows = <T,>(path: string, enabled = true) =>
  useQuery({ queryKey: ["metal", path], queryFn: () => readAll<T>(path), enabled })

// useOne reads a record that may not be there: a 404 is an answer.
const useOne = <T,>(path: string, enabled = true, refetchInterval: number | false | ((q: Query<T | null>) => number | false) = false) =>
  useQuery({
    queryKey: ["metal", path], enabled, refetchInterval,
    queryFn: () => apiFetch<T>(base + path).catch((e) => { if (notFound(e)) return null; throw e }),
  })

const Reference = ({ label = "Reference of your evidence" }: { label?: string }) => (
  <Label className={field}>{label}
    <Input name="evidence" required placeholder="OPS-123" pattern="[A-Za-z0-9][A-Za-z0-9_.:\-]{0,127}" title="An identifier of your ticket or report: letters, digits and _ . : -" />
  </Label>
)

function StepDialog({ step, close }: { step: Step; close: () => void }) {
  const qc = useQueryClient()
  const save = useMutation({
    mutationFn: ({ path, ...opts }: ReqOpts & { path: string }) => apiFetch(base + path, { method: "POST", ...opts }),
    gcTime: 0, // the request can hold a password
    onSuccess: () => {
      toast.success("Request accepted")
      close()
    },
    onSettled: () => qc.invalidateQueries({ queryKey: ["metal"] }),
  })
  return (
    <Dialog open onOpenChange={(o) => !o && close()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{step.title}</DialogTitle>
          <DialogDescription>{step.text}</DialogDescription>
        </DialogHeader>
        <form className="grid min-w-0 gap-4 text-sm" onSubmit={(e) => {
          e.preventDefault()
          const form = new FormData(e.currentTarget)
          save.mutate(step.request((name) => String(form.get(name) ?? "").trim()))
        }}>
          {step.fields}
          <ErrorNote title="Not done" error={save.error} />
          <DialogFooter>
            <Button type="button" variant="outline" onClick={close}>Cancel</Button>
            <Button type="submit" variant={step.danger ? "destructive" : "default"} disabled={save.isPending}>{step.action}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

// enrol records a new server, or with one corrects its record.
const enrol = (site?: Site | null, m?: Machine): Step => ({
  title: m ? `Correct ${m.identity.serial}` : "Enrol a server",
  text: m
    ? "For a replaced disk, network card or mainboard, or a typing error. Record only what you checked at the server. Release a quarantined server afterwards."
    : "Record only what you checked at the server. The portal compares it with what the install agent finds.",
  action: m ? "Save correction" : "Enrol",
  fields: (
    <div className="grid gap-3 sm:grid-cols-2">
      <Label className={field}>Site<Input name="site" required defaultValue={m?.identity.site ?? site?.site} /></Label>
      <Label className={field}>Proxmox node<Input name="proxmox_node" required defaultValue={m?.identity.proxmox_node} /></Label>
      <Label className={field}>Chassis serial<Input name="serial" required defaultValue={m?.identity.serial} /></Label>
      <Label className={field}>Redfish system ID<Input name="system_id" required defaultValue={m?.identity.system_id} placeholder="System.Embedded.1" /></Label>
      <Label className={field}>MAC of the data port<Input name="data_mac" required defaultValue={m?.identity.data_mac} placeholder="3c:ec:ef:00:00:01" /></Label>
      <Label className={field}>Wire VLAN<Input name="wire_vlan" type="number" min={1} max={4094} required defaultValue={m?.identity.wire_vlan} /></Label>
      <Label className={field}>Switch<Input name="switch" required defaultValue={m?.identity.switch} /></Label>
      <Label className={field}>Switch port<Input name="switch_port" required defaultValue={m?.identity.switch_port} /></Label>
      <Label className={`${field} sm:col-span-2`}>Serials of all disks, one per line
        <Textarea name="disk_serials" required rows={3} defaultValue={m?.identity.disk_serials.join("\n")} className="font-mono text-sm" />
      </Label>
      {m?.root_disk && <Label className={`${field} sm:col-span-2`}>Serial of the disk for the system<Input name="root_disk" required defaultValue={m.root_disk} /></Label>}
      <div className="sm:col-span-2"><Reference /></div>
    </div>
  ),
  request: (v) => ({
    ...(m ? { method: "PUT", path: `/machines/${m.id}/identity` } : { path: "/machines" }),
    body: {
      qualification_ref: v("evidence"), ...(m?.root_disk && { root_disk: v("root_disk") }),
      identity: {
        site: v("site"), serial: v("serial"), system_id: v("system_id"), data_mac: v("data_mac"),
        disk_serials: v("disk_serials").split(/\s+/).filter(Boolean),
        switch: v("switch"), switch_port: v("switch_port"), wire_vlan: Number(v("wire_vlan")), proxmox_node: v("proxmox_node"),
      },
    },
  }),
})

const engineLogin = (m: Machine, site: Site): Step => ({
  title: `Engine login of ${m.identity.serial}`,
  text: `The install engine uses this login at the management controller (BMC). It is stored encrypted and never shown again.${m.stock_state === "leased" ? " This server is rented: only the address and the login can change." : ""}`,
  action: "Save login",
  fields: (
    <div className="grid gap-3 sm:grid-cols-2">
      <Label className={field}>Class
        <select className={selectClass} name="class" required defaultValue={m.class ?? ""}>
          <option value="">Choose a class</option>
          {site.rental?.classes.map((c) => <option key={c.slug} value={c.slug}>{c.name} ({c.slug})</option>)}
        </select>
      </Label>
      <Label className={field}>Disk for the system
        <select className={selectClass} name="root_disk" required defaultValue={m.root_disk ?? ""}>
          <option value="">Choose a disk</option>
          {m.identity.disk_serials.map((d) => <option key={d}>{d}</option>)}
        </select>
      </Label>
      <Label className={`${field} sm:col-span-2`}>BMC address<Input name="address" type="url" required pattern="https://.+" placeholder="https://192.0.2.7" title="An https address" /></Label>
      <Label className={field}>User name<Input name="username" required autoComplete="off" /></Label>
      <Label className={field}>Password<Input name="password" type="password" required autoComplete="new-password" /></Label>
    </div>
  ),
  request: (v) => ({
    method: "PUT", path: `/machines/${m.id}/engine`,
    body: { class: v("class"), root_disk: v("root_disk"), bmc_address: v("address"), bmc_username: v("username"), bmc_password: v("password") },
  }),
})

const prepare = (m: Machine): Step => ({
  title: `Prepare ${m.identity.serial}`,
  text: "This erases every disk of the server, then offers it as stock. Switch the server off first: the portal waits for that. Large disks can take days.",
  action: "Erase and prepare", danger: true,
  request: () => ({ path: `/machines/${m.id}/prepare` }),
})

const release = (m: Machine): Step => ({
  title: `Release ${m.identity.serial} from quarantine`,
  text: "Remove the cause and switch the server off first. The server then goes through every step again, and every disk is erased.",
  action: "Erase and prepare again", danger: true, fields: <Reference label="Reference of your finding" />,
  request: (v) => ({ path: `/machines/${m.id}/release-quarantine`, body: { evidence_ref: v("evidence") } }),
})

const retire = (m: Machine): Step => ({
  title: `Retire ${m.identity.serial}`,
  text: "For a server that never comes back. This cannot be undone. A return that waits for it ends without a proof that its disks were erased: erase or destroy them yourself, and take the server off its switch port.",
  action: "Retire for good", danger: true, fields: <Reference label="Reference of what you did with the disks" />,
  request: (v) => ({ path: `/machines/${m.id}/retire`, body: { evidence_ref: v("evidence") } }),
})

function MachineState({ m, rental }: { m: Machine; rental: boolean }) {
  // A rented server has work of the portal while it is installed, switched or returned. Between that its record has ended.
  const works = ["preparing", "cleaning", "leased"].includes(m.stock_state)
  const { data } = useOne<Maintenance>(`/machines/${m.id}/maintenance`, rental && !!m.class && (works || m.stock_state === "quarantined"),
    ({ state: { data } }) => works && data !== null && !data?.ended_at ? 10_000 : false)
  const busy = works && !data?.ended_at
  const reason = m.stock_reason || (!data?.ended_at && data?.reason)
  return (
    <div className="grid gap-1">
      <StatusBadge status={m.stock_state} />
      {busy && data && <span className="text-xs text-muted-foreground">Step {data.step.replace(/_/g, " ")} since {fmtDateTime(data.since)}{data.waiting_for && `, waiting for ${data.waiting_for}`}</span>}
      {data?.step === "quarantine_isolate" && <span className="text-xs text-muted-foreground">Not isolated yet. Release it after that.</span>}
      {reason && <span className="max-w-md text-xs whitespace-normal text-muted-foreground">{reason}</span>}
    </div>
  )
}

function Machines({ site, open }: { site?: Site | null; open: (s: Step) => void }) {
  const list = useQuery({
    queryKey: ["metal", "/machines"], queryFn: () => readAll<Machine>("/machines"),
    refetchInterval: (q) => q.state.data?.some((m) => ["preparing", "cleaning"].includes(m.stock_state)) ? 10_000 : false,
  })
  const columns = useMemo<ColumnDef<Machine, any>[]>(() => [
    {
      id: "serial", accessorFn: (m) => `${m.identity.serial} ${m.id}`, header: sortableHeader("Server"),
      cell: ({ row: { original: m } }) => <><div className="font-medium">{m.identity.serial}</div><div className="font-mono text-xs text-muted-foreground">{m.id}</div></>,
    },
    {
      id: "place", accessorFn: (m) => `${m.identity.proxmox_node} ${m.identity.switch} ${m.identity.switch_port}`, header: "Node and switch port",
      cell: ({ row: { original: m } }) => <>{m.identity.proxmox_node}<div className="text-xs text-muted-foreground">{m.identity.switch} / {m.identity.switch_port}, VLAN {m.identity.wire_vlan}</div></>,
    },
    { id: "class", accessorFn: (m) => m.class ?? "", header: "Class", cell: ({ getValue }) => getValue() || "—" },
    {
      id: "state", accessorFn: (m) => m.stock_state, header: sortableHeader("State"),
      cell: ({ row: { original: m } }) => <MachineState m={m} rental={!!site?.rental} />,
    },
    {
      id: "actions", header: () => null, enableSorting: false, meta: { width: "w-64" },
      cell: ({ row: { original: m } }) => {
        const quarantined = m.stock_state === "quarantined", enrolled = m.stock_state === "enrolled"
        const rental = site?.rental && m.identity.site === site.site
        return (
          <div className="flex flex-wrap justify-end gap-2">
            {rental && (quarantined || (enrolled && !m.node_uuid) || (m.stock_state === "leased" && m.class)) && <Button size="sm" variant="outline" onClick={() => open(engineLogin(m, site))}>Engine login</Button>}
            {rental && enrolled && m.class && <Button size="sm" variant="outline" onClick={() => open(prepare(m))}>Prepare</Button>}
            {rental && quarantined && m.class && <Button size="sm" variant="outline" onClick={() => open(release(m))}>Release</Button>}
            {(quarantined || enrolled) && <Button size="sm" variant="outline" onClick={() => open(enrol(site, m))}>Correct</Button>}
            {(quarantined || enrolled) && <Button size="sm" variant="outline" onClick={() => open(retire(m))}>Retire</Button>}
          </div>
        )
      },
    },
  ], [site, open])
  return (
    <DataTable columns={columns} data={list.data} isLoading={list.isLoading} error={list.error} getRowId={(m) => m.id}
      searchPlaceholder="Search servers…" empty="No servers enrolled."
      toolbar={<Button size="sm" disabled={site === undefined} onClick={() => open(enrol(site))}>Enrol a server</Button>} />
  )
}

type Project = { id: string; name?: string }
function useProjectName() {
  const { data } = useAdminList<Project>("/admin/project")
  return useMemo(() => {
    const names = new Map(data?.data?.map((p) => [p.id, p.name]))
    return (id: string) => names.get(id) ?? id
  }, [data])
}

const leaseColumns: ColumnDef<Lease & { project: string; server: string }, any>[] = [
  { id: "project", accessorFn: (l) => l.project, header: sortableHeader("Project"), cell: ({ row: { original: l } }) => <Link className="underline underline-offset-4" to={`/clients/projects/${l.project_id}`} onClick={(e) => e.stopPropagation()}>{l.project}</Link> },
  { id: "server", accessorFn: (l) => l.server, header: "Server" },
  { id: "mode", accessorFn: (l) => l.assignment_mode, header: "Kind" },
  { id: "state", accessorFn: (l) => l.state, header: sortableHeader("State"), cell: ({ getValue }) => <StatusBadge status={getValue()} /> },
  { id: "created", accessorFn: (l) => l.created_at, header: sortableHeader("Since"), cell: ({ getValue }) => fmtDateTime(getValue()) },
]

function Leases({ open }: { open: (s: Step) => void }) {
  const list = useRows<Lease>("/leases")
  const machines = useRows<Machine>("/machines")
  const [shown, setShown] = useState("")
  const project = useProjectName()
  // The table keeps a row's values: a name that arrives after the lease must make a new row.
  const rows = useMemo(() => {
    const serials = new Map(machines.data?.map((m) => [m.id, m.identity.serial]))
    return list.data?.map((l) => ({ ...l, project: project(l.project_id), server: serials.get(l.machine_id) ?? l.machine_id }))
  }, [list.data, machines.data, project])
  const lease = rows?.find((l) => l.id === shown)
  return (
    <>
      <DataTable columns={leaseColumns} data={rows} isLoading={list.isLoading} error={list.error} getRowId={(l) => l.id}
        onRowClick={(l) => setShown(l.id)} getRowLabel={(l) => `lease of ${l.server}`} empty="No leases." searchPlaceholder="Search leases…" />
      {lease && <LeaseDialog lease={lease} title={`${lease.server} for ${lease.project}`} close={() => setShown("")} open={open} />}
    </>
  )
}

function LeaseDialog({ lease: l, title, close, open }: { lease: Lease; title: string; close: () => void; open: (s: Step) => void }) {
  const receipts = useRows<Receipt>(`/leases/${l.id}/receipts`)
  const port = useOne<Port>(`/leases/${l.id}/port`, true, 10_000)
  const delivery = receipts.data?.filter((r) => r.delivery).at(-1)?.delivery
  const fence = { project_id: l.project_id, generation: l.generation, revision: l.revision }
  const ended = ["returning", "retired", "returned"].includes(l.state) || ["return_held", "isolated"].includes(delivery?.phase ?? "")
  const go = (s: Step) => { close(); open(s) }
  const detach = (): Step => ({
    title: `Detach ${title}`, text: "This closes the port of the server. The project loses its network connection; the lease stays.",
    action: "Detach", danger: true, fields: <Reference />,
    request: (v) => ({ path: `/leases/${l.id}/port`, body: { ...fence, action: "detach", evidence_ref: v("evidence") } }),
  })
  const giveBack = (): Step => ({
    title: `Return ${title}`, action: "Record the return", danger: true, fields: <Reference label="Reference of the authorized return" />,
    text: l.assignment_mode === "rental"
      ? "The charge ends now. The server is switched off and isolated, and every disk is erased."
      : "The project cannot use this lease any more. The address stays held until you have proved the isolation and the erase.",
    request: (v) => {
      const evidence_ref = v("evidence")
      if (l.assignment_mode === "rental") return { path: `/leases/${l.id}/return`, body: { project_id: l.project_id, evidence_ref } }
      // A lease with a managed delivery takes no plain transition any more.
      if (delivery) return { path: `/leases/${l.id}/delivery`, body: { ...fence, machine_id: l.machine_id, node_uuid: delivery.node_uuid, step: "request_return", evidence_ref } }
      return { path: `/leases/${l.id}/transitions`, body: { ...fence, action: "begin_return", evidence_ref } }
    },
  })
  const restore = (): Step => ({
    title: `Restore ${title}`, action: "Restore", fields: <Reference label="Reference of your finding" />,
    text: "The project gets the server back with its disks and its address, over a new port. The charge starts again now.",
    request: (v) => ({ path: `/leases/${l.id}/restore`, body: { project_id: l.project_id, evidence_ref: v("evidence") } }),
  })
  return (
    <Dialog open onOpenChange={(o) => !o && close()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription className="font-mono text-xs">{l.id}</DialogDescription>
        </DialogHeader>
        <Facts rows={[
          ["State", <StatusBadge key="state" status={l.state} />],
          ["Delivery", delivery ? <StatusBadge key="phase" status={delivery.phase} /> : "Not started"],
          ...(port.data?.network_down ? [["Network", "Down. The portal connects the server again by itself"] as Fact] : []),
          ["Port", port.data ? `${port.data.stage_seen}${port.data.stage_wanted === port.data.stage_seen ? "" : `, ${port.data.stage_wanted} wanted`}${port.data.verified ? "" : " (not confirmed)"}` : "None"],
          ...(port.data ? [["Last check", port.data.checked_at ? fmtDateTime(port.data.checked_at) : "Not yet"] as Fact] : []),
          ...(port.data?.fault ? [["Fault", port.data.fault] as Fact] : []),
          ...(port.data?.check_error ? [["Check failed", port.data.check_error] as Fact] : []),
        ]} />
        <ErrorNote title="Could not read the port" error={port.error} />
        <ErrorNote title="Could not read the receipts" error={receipts.error} />
        <Table aria-label="Receipts">
          <TableHeader><TableRow><TableHead>Recorded</TableHead><TableHead>Action</TableHead><TableHead>Result</TableHead><TableHead>Reference</TableHead></TableRow></TableHeader>
          <TableBody>
            {receipts.data?.map((r) => (
              <TableRow key={r.revision}>
                <TableCell>{fmtDateTime(r.recorded_at)}<div className="text-xs text-muted-foreground">{r.recorded_by}</div></TableCell>
                <TableCell>{(r.delivery?.step ?? r.action).replace(/_/g, " ")}</TableCell>
                <TableCell>{r.state.replace(/_/g, " ")}<div className="text-xs text-muted-foreground">{(r.delivery?.outcome ?? r.ironic?.outcome ?? "").replace(/_/g, " ")}</div></TableCell>
                <TableCell className="font-mono text-xs">{r.evidence_ref}</TableCell>
              </TableRow>
            ))}
            {receipts.data?.length === 0 && <TableRow><TableCell colSpan={4}>No receipts yet.</TableCell></TableRow>}
          </TableBody>
        </Table>
        <DialogFooter>
          {l.assignment_mode === "dedicated" && port.data?.stage_wanted === "customer" && <Button variant="outline" onClick={() => go(detach())}>Detach</Button>}
          {l.assignment_mode === "rental" && l.state === "quarantined" && delivery?.phase === "quarantined" && port.data && <Button variant="outline" onClick={() => go(restore())}>Restore</Button>}
          {!ended && receipts.isSuccess && <Button variant="destructive" onClick={() => go(giveBack())}>Return</Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

type Fact = [string, ReactNode]
const Facts = ({ rows }: { rows: Fact[] }) => (
  <dl className="grid gap-x-6 gap-y-2 text-sm sm:grid-cols-[max-content_1fr]">
    {rows.map(([name, value]) => (
      <div key={name} className="contents"><dt className="text-muted-foreground">{name}</dt><dd className="min-w-0 break-words">{value}</dd></div>
    ))}
  </dl>
)

function WireScript() {
  const script = useMutation({
    mutationFn: ({ node, port }: Record<string, string>) => fetchText(`${base}/wire-script?${new URLSearchParams({ node, port })}`),
  })
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base">Wire script</CardTitle>
        <CardDescription>The command that sets up the wire bridge on one node. Read it, then paste it into a root shell on that node. Showing it changes nothing.</CardDescription>
      </CardHeader>
      <CardContent className="grid gap-4">
        <form className="flex flex-wrap items-end gap-3" onSubmit={(e) => {
          e.preventDefault()
          script.mutate(Object.fromEntries(new FormData(e.currentTarget)) as Record<string, string>)
        }}>
          <Label className={field}>Node<Input name="node" required placeholder="pve1" /></Label>
          <Label className={field}>Port to the switch<Input name="port" required placeholder="eno2" /></Label>
          <Button type="submit" variant="outline" disabled={script.isPending}>Show script</Button>
        </form>
        <ErrorNote title="No script" error={script.error} />
        {script.data && <CopyBlock text={script.data} label={`wire script of ${script.variables.node}`} />}
      </CardContent>
    </Card>
  )
}

function Settings({ site, open }: { site: Site; open: (s: Step) => void }) {
  const nodes = useRows<Qualification>("/qualifications")
  const limits = useRows<Limit>("/projects", !!site.rental)
  const project = useProjectName()
  const r = site.rental
  const qualify: Step = {
    title: "Record a node test", action: "Record",
    text: "Test routing, answers from outside and closed ports with a disposable server first. The record ends when the node restarts or its setup changes.",
    fields: <><Label className={field}>Node<Input name="node" required /></Label><Reference label="Reference of the test report" /></>,
    request: (v) => ({ path: "/qualifications", body: { node: v("node"), evidence_ref: v("evidence") } }),
  }
  const limit: Step = {
    title: "Set the limit of a project", action: "Save",
    text: "Only a project with a limit can rent servers. 0 stops new rentals and cancels none.",
    fields: <><Label className={field}>Project ID<Input name="project" required /></Label><Label className={field}>Servers at most<Input name="max" type="number" min={0} max={2147483647} required /></Label></>,
    request: (v) => ({ method: "PUT", path: `/projects/${encodeURIComponent(v("project"))}/limit`, body: { max_machines: Number(v("max")) } }),
  }
  return (
    <div className="grid grid-cols-1 gap-6">
      <Card>
        <CardHeader><CardTitle className="text-base">Site file</CardTitle><CardDescription>Read when the API starts. Change the file and restart the API to change these values.</CardDescription></CardHeader>
        <CardContent>
          <Facts rows={[
            ["Site", site.site], ["Proxmox provider", site.serviceId],
            ["Wire", `${site.wire.bridge}, MTU ${site.wire.mtu}`],
            ["Port VM", `${site.wire.portTemplate} on ${site.wire.portStorage}`],
            ["Install engine", site.engine?.url ?? "None"],
            ...(r ? [
              ["Service network", `${r.service.bridge}, ${r.service.cidr}, gateway ${r.service.gateway}`],
              ["Agent addresses", `${r.service.agentFirst} to ${r.service.agentLast}`],
              ["Agents may reach", r.service.allow.join(", ")], ["Engine calls from", r.service.conductorCidr],
              ["DNS", r.dns.join(", ")],
              ["Images", r.images.map((i) => i.name).join(", ")],
              ["Classes", r.classes.map((c) => `${c.name} (${c.vcpus} vCPU, ${c.ramMb} MiB, ${c.diskGb} GB)`).join(", ")],
            ] as Fact[] : [["Rental", "Not set up"]] as Fact[]),
          ]} />
        </CardContent>
      </Card>
      <WireScript />
      <Card>
        <CardHeader><div className="flex flex-wrap items-center justify-between gap-2"><CardTitle className="text-base">Tested nodes</CardTitle><Button size="sm" variant="outline" onClick={() => open(qualify)}>Record a node test</Button></div></CardHeader>
        <CardContent>
          <ErrorNote title="Could not read the nodes" error={nodes.error} />
          <Table aria-label="Tested nodes">
            <TableHeader><TableRow><TableHead>Node</TableHead><TableHead>Tested</TableHead><TableHead>Report</TableHead><TableHead>Status</TableHead></TableRow></TableHeader>
            <TableBody>
              {nodes.data?.map((n) => <TableRow key={n.node}><TableCell>{n.node}</TableCell><TableCell>{fmtDateTime(n.qualified_at)}</TableCell><TableCell className="font-mono text-xs">{n.evidence_ref}</TableCell><TableCell className="whitespace-normal">{n.ended ? `Test again: ${n.ended}` : "Valid at the last check"}</TableCell></TableRow>)}
              {nodes.data?.length === 0 && <TableRow><TableCell colSpan={4}>No node was tested. A server cannot be prepared or connected before that.</TableCell></TableRow>}
            </TableBody>
          </Table>
        </CardContent>
      </Card>
      {r && (
        <Card>
          <CardHeader><div className="flex flex-wrap items-center justify-between gap-2"><CardTitle className="text-base">Project limits</CardTitle><Button size="sm" variant="outline" onClick={() => open(limit)}>Set a limit</Button></div></CardHeader>
          <CardContent>
            <ErrorNote title="Could not read the limits" error={limits.error} />
            <Table aria-label="Project limits">
              <TableHeader><TableRow><TableHead>Project</TableHead><TableHead>Rented now</TableHead><TableHead>At most</TableHead><TableHead>Own ISO</TableHead></TableRow></TableHeader>
              <TableBody>
                {limits.data?.map((p) => <TableRow key={p.project_id}><TableCell>{project(p.project_id)}</TableCell><TableCell>{p.rentals}</TableCell><TableCell>{p.max_machines}</TableCell><TableCell>{p.iso ? "Allowed" : "No"}</TableCell></TableRow>)}
                {limits.data?.length === 0 && <TableRow><TableCell colSpan={4}>No project may rent servers yet.</TableCell></TableRow>}
              </TableBody>
            </Table>
          </CardContent>
        </Card>
      )}
    </div>
  )
}

export default function MetalPage() {
  const me = useAdminMe()
  const allowed = hasPermission(me.data?.permissions ?? [], "admin:service:manage")
  const site = useOne<Site>("/site", allowed)
  const [tab, setTab] = useTabParam("servers")
  const [step, setStep] = useState<Step | null>(null)
  if (me.isLoading) return <p>Loading…</p>
  if (!allowed) return <p role="alert">{me.error?.message || "Physical servers need admin:service:manage."}</p>
  return (
    <>
      <PageHeader title="Physical servers" eyebrow="System" description="Enrol servers, prepare them as stock and follow their leases."
        actions={<Button variant="link" asChild><Link to="/docs/platform-admin/cloud/physical-servers">Guide</Link></Button>} />
      <ErrorNote title="Could not read the site file" error={site.error} />
      <Tabs value={tab} onValueChange={setTab}>
        <TabsList>
          <TabsTrigger value="servers">Servers</TabsTrigger>
          <TabsTrigger value="leases">Leases</TabsTrigger>
          <TabsTrigger value="settings">Settings</TabsTrigger>
        </TabsList>
        <TabsContent value="servers" className="mt-4"><Machines site={site.isLoadingError ? null : site.data} open={setStep} /></TabsContent>
        <TabsContent value="leases" className="mt-4"><Leases open={setStep} /></TabsContent>
        <TabsContent value="settings" className="mt-4">
          {site.data ? <Settings site={site.data} open={setStep} /> : site.data === null && <p>This installation has no site file (PROXCLOUD_METAL_SITE_FILE). Without it servers can be enrolled and leased, but not prepared by the portal.</p>}
        </TabsContent>
      </Tabs>
      {step && <StepDialog step={step} close={() => setStep(null)} />}
    </>
  )
}
