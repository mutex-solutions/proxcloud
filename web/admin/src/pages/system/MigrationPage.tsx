import { useState } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQuery } from "@tanstack/react-query"
import { toast } from "sonner"
import { PageHeader } from "@/components/layout/PageHeader"
import { Alert, AlertDescription } from "@/components/ui/alert"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { Textarea } from "@/components/ui/textarea"
import { ApiError, apiFetch } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"
import { fmtBytes, fmtDateTime } from "@/lib/format"
import { useAdminList } from "@/lib/hooks"
import { cidr4, ip4 } from "@/pages/platform/model"
import type { CloudProvider } from "./CloudProvidersPage"

type RepairAddress = { address: string; prefix: number; gateway: string }
type Migration = {
  id: string; revision: number; state: string; reason?: string; wasReady: boolean; serverId?: string; updatedAt: string
  serviceId: string; providerDisabled?: boolean; projectId: string; projectInactive?: boolean; node: string; storage: string; firmware: string
  disks: { source: string; slot: string; bytes: number; upid?: string; result?: string }[]
  vm: { vmid: number; disks?: Record<string, string>; task: { action: string; upid?: string; result?: string } }
  repair: {
    status: string; iso?: string; agent?: string
    network?: RepairAddress & { mac: string; dns: string[] }
    inspection?: {
      os: string; bootDisk: number | null; clean: boolean | null; cloudInit: boolean | null; agentInstalled: boolean | null
      nics: { name: string; addresses: string[] }[]
    }
  }
  handoverRefused?: boolean
  customer?: { rowId: string }
  target?: { name: string; flavorId: string; networkId: string; start?: boolean }
  address?: { ip: string; prefix: number }
}
type Result = { id: string; status: number; error?: string }
type Project = { id: string; name: string; status: string; services?: { serviceId: string }[] }
type Flavor = { slug: string; active: boolean; gpuCount?: number; vcpus: number; ramMb: number }
type Subnet = { cidr: string; gateway: string; staticPool?: boolean }
type Resource = {
  id: string; externalId: string; type: string; serviceId: string; projectId: string
  data?: { network?: Subnet & { name: string; vnet: string; status: string; subnetDetails?: Subnet[] } }
}
type Panel = { kind: "new" } | { kind: "detail"; id: string } | { kind: "live"; copies: Migration[] }

const base = "/admin/migrations"
const selectClass = "h-9 w-full min-w-0 border border-input bg-background px-2 text-sm focus-visible:outline-ring"
const field = "grid min-w-0 gap-2"
const limits = "One private network card, no second card and no public address yet. Use a load balancer for incoming traffic. Outgoing traffic needs SNAT or a router on the private network."

// Match pve.staticHostRange and exclude the gateway. Only Go live can check availability.
function inStaticPool({ address, prefix, gateway }: RepairAddress, subnet?: Subnet) {
  const pool = subnet ? cidr4(subnet.cidr ?? "", true) : cidr4(`${address}/${prefix}`)
  if (!pool || pool.bits !== prefix || prefix < 1 || prefix > 30 || (subnet && subnet.gateway !== gateway)) return false
  const ip = ip4(address), gw = ip4(gateway)
  return ip >= pool.first + (prefix <= 28 ? 10 : 1) && ip < pool.last && ip !== gw && gw > pool.first && gw < pool.last
}

function inactiveReason(m?: Migration) {
  if (m?.providerDisabled) return `Provider ${m.serviceId} is disabled. Re-enable it before going live.`
  if (m?.projectInactive) return `Project ${m.projectId} is inactive. Re-enable it before going live.`
}

function canGoLive(m: Migration) {
  return !m.customer && m.state === "ready" && !inactiveReason(m) && (!m.repair.network || inStaticPool(m.repair.network))
}

// A lost request: no task ID came back. The worker can settle these from what Proxmox shows, before it removes anything.
function isLost({ vm: { task } }: Migration) {
  return ["create", "tag", "copy", "remove"].includes(task.action) && !task.result && !task.upid
}

// MigrationAction accepts an in-flight cancellation. Once idle, any other unresolved task needs a known task ID.
function canCancel(m: Migration) {
  const task = m.vm.task
  if (m.serverId || (task.action === "start" && m.state !== "ready")) return false
  if (["checking", "copying", "repairing"].includes(m.state)) return true
  return ["ready", "attention"].includes(m.state) && (isLost(m) || !(task.action && !task.result && !task.upid))
}

function Details({ copy: m }: { copy: Migration }) {
  const { inspection, network, agent, status, iso } = m.repair
  const { task } = m.vm
  const inactive = inactiveReason(m)
  const yesNo = (value: boolean | null) => value == null ? "unknown" : value ? "yes" : "no"
  return (
    <div className="grid min-w-0 gap-4 text-sm [overflow-wrap:anywhere]">
      <div>
        <p>Project {m.projectId} · Provider {m.serviceId} · {m.node} / {m.storage} · {m.firmware?.toUpperCase()}</p>
        <p>{m.vm.vmid ? `VM ${m.vm.vmid} · ` : ""}Revision {m.revision} · Updated {fmtDateTime(m.updatedAt)}</p>
        {task.action && <p>Task: {task.action} · {task.result || "unconfirmed"} {task.upid}</p>}
      </div>
      {inactive && <p role="alert" className="text-destructive-text">{inactive}</p>}
      {m.reason && <p className="font-medium text-destructive-text">{m.reason}</p>}
      {m.state === "attention" && (
        <Alert variant="destructive"><AlertDescription>
          {m.handoverRefused ? "Keep the original off. Fix the project or pool permissions, then choose Retry. This only retries the pool move. It does not copy disks or start the VM again."
            : m.serverId || task.action === "start" ? "The VM may be running. Keep the original off. Check the VM, the start task and both pools in Proxmox before intervening."
            : !canCancel(m) ? "The task ID is missing. Check the task and VM in Proxmox. Do not remove the disks or start another copy."
            : isLost(m) ? "The task ID is missing. Cancel first checks that no task runs and that the VM and its disks are as recorded. If it cannot prove this, it removes nothing and the reason names what to check."
            : m.customer ? "Check the staged VM before cancelling. The customer can submit a new server request."
            : m.wasReady ? "Check the VM identity, disks and pool before cancelling. Retry cannot make a fresh copy after ready."
            : "Check the task, VM and source files. Retry makes a fresh copy with the original file fingerprints and repair CD digest. If you re-exported a disk or need different settings, cancel and start a new copy."}
        </AlertDescription></Alert>
      )}
      <div>
        <h3 className="text-eyebrow mb-1">Disks in boot order</h3>
        <ol className="divide-y">{m.disks.map((d) => (
          <li key={d.slot} className="py-1">
            <p>{d.slot}: {d.source} · {fmtBytes(d.bytes)} · {d.result || (d.upid ? "task sent" : "not copied")}</p>
            {d.upid && <p className="text-xs text-muted-foreground">{d.upid}</p>}
            {m.vm.disks?.[d.slot] && <p>Target: {m.vm.disks[d.slot]}</p>}
          </li>
        ))}</ol>
        {m.vm.disks?.efidisk0 && <p>EFI variables: {m.vm.disks.efidisk0}</p>}
      </div>
      {inspection && <div>
        <h3 className="text-eyebrow mb-1">Guest inspection</h3>
        <p>System: {inspection.os} · Boot disk index: {inspection.bootDisk ?? "unknown"} · Clean: {yesNo(inspection.clean)}</p>
        <p>Cloud-init: {yesNo(inspection.cloudInit)} · Agent installed: {yesNo(inspection.agentInstalled)}</p>
        {inspection.nics?.map((nic) => <p key={nic.name}>{nic.name}: {nic.addresses?.join(", ") || "no address"}</p>)}
      </div>}
      <div>
        <h3 className="text-eyebrow mb-1">Repair</h3>
        <p>{status}{iso && ` · ${iso}`}{agent && ` · Guest agent: ${agent}`}</p>
        {agent === "firstBoot" && <p>The guest needs access to its package sources on first boot.</p>}
        {network && <p>{network.address}/{network.prefix} · Gateway {network.gateway} · MAC {network.mac}{network.dns?.length ? ` · DNS ${network.dns.join(", ")}` : ""}</p>}
        {m.state === "ready" && network && !inStaticPool(network) && <p role="alert" className="text-destructive-text">The repair address is outside the static pool. Check that you have another copy, then cancel and start a new copy with a different address.</p>}
        {status === "skipped" && <p>Configure the assigned private address in the guest yourself.</p>}
      </div>
      {m.target && <div>
        <p>Server: {m.target.name} · {m.target.flavorId} · Network {m.target.networkId}</p>
        {m.address && <p>Assigned address: {m.address.ip}/{m.address.prefix}</p>}
        {m.state === "ready" && <p>Use the same name, flavor and network after a refused start.</p>}
        {m.state === "going-live" && <p>The VM may be running. Handover is not confirmed yet.</p>}
      </div>}
      {m.state === "live" && m.serverId && <p>
        <Link className="text-primary-text underline" to={`/clients/cloud-resources/${encodeURIComponent(m.serverId)}`}>View server {m.serverId}</Link>.
        {" "}To go back, stop the new server and verify it is off before starting the original. The original lacks all later writes.
      </p>}
    </div>
  )
}

function NewCopy({ canListProjects, busy, submit }: { canListProjects: boolean; busy: boolean; submit: (body: unknown) => void }) {
  const providers = useAdminList<CloudProvider>("/admin/service")
  const projects = useAdminList<Project>("/admin/project", canListProjects)
  const [serviceId, setServiceId] = useState("")
  const [error, setError] = useState("")
  const available = providers.data?.data?.filter((s) => s.config?.provider === "proxmox" && s.status !== "DISABLED") ?? []
  const iso = available.find((s) => s.id === serviceId)?.config?.migration?.toolISO
  const repair = typeof iso === "string" && iso
  const attached = projects.data?.data?.filter((p) => p.status === "ENABLED" && p.services?.some((s) => s.serviceId === serviceId)) ?? []
  return (
    <form className="grid min-w-0 gap-4 text-sm" onSubmit={(e) => {
      e.preventDefault()
      const form = new FormData(e.currentTarget)
      const value = (key: string) => String(form.get(key) ?? "").trim()
      const disks = value("disks").split(/\n/).map((s) => s.trim()).filter(Boolean)
      if (!disks.length || disks.length > 16 || new Set(disks).size !== disks.length || disks.some((d) => !/^[a-zA-Z][\w.-]*:import\/[\w][\w.-]*\.(raw|qcow2|vmdk)$/.test(d))) {
        setError("Enter 1 to 16 distinct import volume IDs, one per line.")
        return
      }
      const dns = value("dns").split(/[,\s]+/).filter(Boolean)
      if (dns.length > 3) { setError("Enter up to three DNS servers."); return }
      const network = {
        address: value("address"), prefix: Number(value("prefix")), gateway: value("gateway"), dns,
        ...(value("mac") ? { mac: value("mac") } : {}),
      }
      if (repair && !inStaticPool(network)) {
        setError("Choose a host address in the static pool and a different gateway in the same subnet.")
        return
      }
      setError("")
      submit({
        serviceId, projectId: value("project"), node: value("node"), storage: value("storage"), firmware: value("firmware"), disks,
        ...(repair ? { network } : {}),
      })
    }}>
      <p>{limits} If you need a load balancer, check for a public network, a free address and a load balancer image first.</p>
      <div className="grid gap-3 sm:grid-cols-2">
        <Label className={field}>Provider
          <select className={selectClass} required value={serviceId} onChange={(e) => setServiceId(e.target.value)}>
            <option value="">Choose a Proxmox provider</option>
            {available.map((s) => <option key={s.id} value={s.id}>{s.name} ({s.id})</option>)}
          </select>
        </Label>
        <Label className={field} key={serviceId}>Project
          {canListProjects ? <select className={selectClass} name="project" required defaultValue="">
            <option value="">{serviceId && !projects.isLoading && !attached.length ? "No active projects attached" : "Choose a project"}</option>
            {attached.map((p) => <option key={p.id} value={p.id}>{p.name} ({p.id})</option>)}
          </select> : <Input name="project" required placeholder="Attached project ID" />}
        </Label>
        <Label className={field}>Node<Input name="node" required /></Label>
        <Label className={field}>Target store<Input name="storage" required /></Label>
        <Label className={field}>Firmware
          <select className={selectClass} name="firmware"><option value="bios">BIOS</option><option value="uefi">UEFI</option></select>
        </Label>
      </div>
      {(providers.error || projects.error) && <p role="alert">{providers.error?.message || projects.error?.message}</p>}
      <div className={field}>
        <Label htmlFor="files">Disk files (boot disk first)</Label>
        <Textarea id="files" name="disks" required rows={3} placeholder="files:import/system.qcow2" className="font-mono text-sm" />
        <p className="text-muted-foreground">List all disks in order, one import volume ID per line. Use 1–16 raw, qcow2 or vmdk files, up to 200 GiB each. Do not change them while copying.</p>
      </div>
      {repair ? <fieldset key={serviceId} className="grid min-w-0 gap-3 sm:grid-cols-2">
        <legend className="mb-2 font-medium">Linux repair · {repair}</legend>
        <p className="sm:col-span-2">Use a free address from the private network's static pool, without DHCP. On /28 or larger subnets, the first nine host addresses are reserved. Repair writes the address. Only Go live checks availability and reserves it.</p>
        <Label className={field}>IPv4 address<Input name="address" required /></Label>
        <Label className={field}>Prefix length<Input name="prefix" type="number" min={1} max={30} required /></Label>
        <Label className={field}>Gateway<Input name="gateway" required /></Label>
        <Label className={field}>DNS servers (up to three, optional)<Input name="dns" /></Label>
        <Label className={field}>MAC (optional)<Input name="mac" pattern="[0-9a-f][02468ace](:[0-9a-f]{2}){5}" title="Lowercase unicast MAC" /></Label>
      </fieldset> : serviceId && <p>No repair CD. Configure the assigned address in the guest after Go live.</p>}
      {error && <p role="alert" className="text-destructive-text">{error}</p>}
      <DialogFooter><Button disabled={busy} type="submit">Start copy</Button></DialogFooter>
    </form>
  )
}

function Target({ copy: m, canListNetworks }: { copy: Migration; canListNetworks: boolean }) {
  const pinned = m.target
  const repair = m.repair.network
  const flavors = useAdminList<Flavor>("/admin/flavors", !pinned)
  const resources = useAdminList<Resource>(`/admin/cloud-resource/project/${encodeURIComponent(m.projectId)}`, canListNetworks && !pinned)
  const cpus = flavors.data?.data?.filter((f) => f.active && !f.gpuCount && f.vcpus > 0 && f.ramMb > 0) ?? []
  const networks = resources.data?.data?.filter((r) => {
    const n = r.data?.network
    if (r.type !== "NETWORK" || r.projectId !== m.projectId || r.serviceId !== m.serviceId || !n?.vnet || n.status !== "ACTIVE") return false
    if (!repair) return n.staticPool === true
    const subnets = n.subnetDetails?.length ? n.subnetDetails : [n]
    return subnets.some((s) => s.staticPool === true && inStaticPool(repair, s))
  }) ?? []
  return (
    <fieldset className="grid min-w-0 gap-3 border-t pt-3 sm:grid-cols-2">
      <legend className="max-w-full pr-2 font-medium [overflow-wrap:anywhere]">
        {m.disks[0]?.source} · Project {m.projectId}
        <span className="block text-xs text-muted-foreground">{m.id} · {m.serviceId} / {m.node} / {m.storage}</span>
      </legend>
      <p className="sm:col-span-2">
        {m.address && `Reserved address: ${m.address.ip}/${m.address.prefix}. `}
        {repair ? `Repaired for ${repair.address}/${repair.prefix}, gateway ${repair.gateway}.` : "Configure the assigned address in the guest yourself."}
        {pinned && " A refused start keeps the same name, flavor and network."}
      </p>
      <Label className={field}>Server name<Input name={`${m.id}-name`} defaultValue={pinned?.name} readOnly={!!pinned} required /></Label>
      <Label className={field}>CPU flavor
        {pinned ? <Input readOnly value={pinned.flavorId} /> : <select className={selectClass} name={`${m.id}-flavor`} required defaultValue="">
          <option value="">{flavors.isLoading || cpus.length ? "Choose a size" : "No active CPU flavors"}</option>
          {cpus.map((f) => <option key={f.slug} value={f.slug}>{f.slug} · {f.vcpus} vCPU · {f.ramMb} MiB</option>)}
        </select>}
      </Label>
      <Label className={field}>Private network
        {pinned ? <Input readOnly value={pinned.networkId} /> : canListNetworks ? <select className={selectClass} name={`${m.id}-network`} required defaultValue="">
          <option value="">{resources.isLoading || networks.length ? "Choose a network with a static pool" : "No matching private network"}</option>
          {networks.map((r) => <option key={r.id} value={r.externalId || r.id}>{r.data?.network?.name} ({r.externalId || r.id})</option>)}
        </select> : <Input name={`${m.id}-network`} placeholder="Network ID with a static pool" required />}
      </Label>
      <Label><Checkbox name={`${m.id}-start`} defaultChecked={pinned?.start !== false} />Start server</Label>
      {(resources.error || flavors.error) && <p role="alert">{resources.error?.message || flavors.error?.message}</p>}
    </fieldset>
  )
}

export default function MigrationPage() {
  const me = useAdminMe()
  const allowed = (key: string) => hasPermission(me.data?.permissions ?? [], key)
  const read = allowed("admin:service:read")
  const write = allowed("admin:service:manage") && allowed("admin:project:update")
  // The list returns the complete records, including the task, inspection and revision.
  const list = useQuery({
    queryKey: [base], queryFn: () => apiFetch<Migration[]>(base), enabled: read,
    refetchInterval: (q) => q.state.data?.some((m) => ["checking", "copying", "repairing", "going-live", "cancelling"].includes(m.state)) ? 5000 : false,
  })
  const rows = list.data ?? []
  const [selected, setSelected] = useState<Migration[]>([])
  const currentReady = (copy: Migration) => rows.some((m) => m.id === copy.id && m.revision === copy.revision && canGoLive(m))
  const ready = selected.filter(currentReady)
  const [panel, setPanel] = useState<Panel | null>(null)
  const detail = panel?.kind === "detail" && rows.find((m) => m.id === panel.id)
  const [notice, setNotice] = useState("")
  const reload = async (message: string, conflict: boolean) => {
    const { isSuccess } = await list.refetch()
    setPanel(null)
    setSelected([])
    setNotice(message + (conflict && isSuccess ? "\nReloaded the current revisions. Review the copies before trying again." : ""))
  }
  const save = useMutation({
    mutationFn: ({ suffix, body }: { suffix: string; body: unknown }) => apiFetch<Migration | Result[]>(base + suffix, { body }),
    onSuccess: async (result) => {
      const failed = Array.isArray(result) ? result.filter((r) => r.status !== 202) : []
      if (!failed.length) toast.success("Request accepted")
      await reload(failed.map((r) => `${r.id}: ${r.error || r.status}`).join("\n"), failed.some((r) => r.status === 409))
    },
    onError: async (error) => {
      if (error instanceof ApiError && error.status === 409) await reload(error.message, true)
    },
  })
  const show = (next: Panel) => {
    save.reset()
    setNotice("")
    // Project and provider status can change without a new copy revision.
    if (next.kind === "live" || (next.kind === "detail" && write && rows.some((m) => m.id === next.id && m.state === "ready"))) void list.refetch()
    setPanel(next)
  }
  const act = (m: Migration, action: "cancel" | "retry") => {
    const question = m.handoverRefused ? "Retry only the pool move? The VM may already be running. Keep the original off."
      : action === "cancel" ? "Cancel this migration and remove the staged copy?" : "Remove the staged copy and retry from the same files?"
    const warning = m.handoverRefused ? "" : "\nThe source files are not deleted. Make sure you still have another copy."
    if (window.confirm(`${question}\n${m.id} · Project ${m.projectId}${warning}`)) {
      save.mutate({ suffix: `/${encodeURIComponent(m.id)}/${action}`, body: { revision: m.revision } })
    }
  }
  if (me.isLoading) return <p>Loading…</p>
  if (!read) return <p role="alert">{me.error?.message || "Migration requires admin:service:read."}</p>
  const busy = save.isPending
  const checking = list.isFetching || list.isError
  const changed = panel?.kind === "live" && panel.copies.find((copy) => !currentReady(copy))
  return (
    <>
      <PageHeader title="Migration" description="Copy disks from a Proxmox import store. Ready copies stay stopped until you hand them over."
        actions={<>
          <Button variant="link" asChild><Link to="/docs/platform-admin/cloud/migration">Guide</Link></Button>
          <Button variant="outline" disabled={list.isFetching} onClick={() => void list.refetch()}>Refresh</Button>
          {write && ready.length > 0 && <Button variant="outline" onClick={() => show({ kind: "live", copies: ready })}>Go live ({ready.length})</Button>}
          {write && <Button onClick={() => show({ kind: "new" })}>New copy</Button>}
        </>} />
      {notice && <Alert variant="destructive" className="mb-4"><AlertDescription className="whitespace-pre-line">{notice}</AlertDescription></Alert>}
      {list.error ? <p role="alert">{list.error.message}</p> : list.isLoading ? <p>Loading…</p> : !rows.length ? <p>No disk copies yet.</p> : (
        <Card><CardContent className="pt-6">
          <Table>
            <TableHeader><TableRow>
              {write && <TableHead><span className="sr-only">Select up to 32 ready copies</span></TableHead>}
              <TableHead>Copy</TableHead><TableHead>State</TableHead><TableHead>Project</TableHead>
              <TableHead>Target</TableHead><TableHead>Progress</TableHead><TableHead>Reason</TableHead>
            </TableRow></TableHeader>
            <TableBody>{rows.map((m) => (
              <TableRow key={m.id}>
                {write && <TableCell>{canGoLive(m) && <Checkbox aria-label={`Select ${m.id}`} checked={ready.some((r) => r.id === m.id)}
                  disabled={ready.length >= 32 && !ready.some((r) => r.id === m.id)}
                  onCheckedChange={(on) => setSelected(on ? [...ready, m] : ready.filter((r) => r.id !== m.id))} />}</TableCell>}
                <TableCell className="max-w-64 whitespace-normal [overflow-wrap:anywhere]">
                  <Button variant="link" className="h-auto max-w-full justify-start p-0 text-left whitespace-normal" aria-label={`Details for ${m.id}`} onClick={() => show({ kind: "detail", id: m.id })}>{m.target?.name || m.disks[0]?.source || m.id}</Button>
                  <div className="text-xs text-muted-foreground">{m.id}</div>
                </TableCell>
                <TableCell><Badge variant={m.state === "attention" ? "destructive" : m.state === "ready" ? "default" : "secondary"}>{m.state}</Badge></TableCell>
                <TableCell>{m.projectId}</TableCell>
                <TableCell>{m.node} / {m.storage}<div className="text-xs text-muted-foreground">{m.serviceId}</div></TableCell>
                <TableCell>{m.disks.filter((d) => d.result === "ok").length} / {m.disks.length} disks</TableCell>
                <TableCell className="min-w-32 whitespace-normal [overflow-wrap:anywhere]">{m.reason || "—"}</TableCell>
              </TableRow>
            ))}</TableBody>
          </Table>
        </CardContent></Card>
      )}
      {panel && (panel.kind === "detail" ? !!detail : write) && <Dialog open onOpenChange={(open) => { if (!open && !busy) setPanel(null) }}>
        <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto sm:max-w-2xl" showCloseButton={!busy}>
          <DialogHeader>
            <DialogTitle>{detail ? `Copy ${detail.id}` : panel.kind === "new" ? "New copy" : "Go live"}</DialogTitle>
            <DialogDescription>{detail ? detail.state : panel.kind === "new" ? "The first disk boots. Match the original firmware." : "Keep the original server off. A disk file cannot tell us whether it is running."}</DialogDescription>
          </DialogHeader>
          {detail && <>
            <Details copy={detail} />
            {write && <DialogFooter>
              {canCancel(detail) && <Button variant="destructive" disabled={busy} onClick={() => act(detail, "cancel")}>Cancel</Button>}
              {!detail.customer && detail.state === "attention" && (detail.serverId ? detail.handoverRefused : canCancel(detail) && !detail.wasReady) && (
                <Button disabled={busy} onClick={() => act(detail, "retry")}>Retry</Button>
              )}
              {canGoLive(detail) && <Button disabled={busy || checking} onClick={() => show({ kind: "live", copies: [detail] })}>Go live</Button>}
            </DialogFooter>}
          </>}
          {panel.kind === "new" && <NewCopy canListProjects={allowed("admin:project:read")} busy={busy} submit={(body) => save.mutate({ suffix: "", body })} />}
          {panel.kind === "live" && (changed ? <p role="alert">
            {inactiveReason(rows.find((m) => m.id === changed.id)) ?? "A selected copy changed. Close this dialog and review the current revisions."}
          </p> : (
            <form className="grid min-w-0 gap-4 text-sm" onSubmit={(e) => {
              e.preventDefault()
              if (checking || busy) return
              const form = new FormData(e.currentTarget)
              const migrations = panel.copies.map(({ id, revision, projectId, target }) => ({
                id, revision, projectId, name: String(form.get(`${id}-name`)).trim(), start: form.has(`${id}-start`),
                flavorId: target?.flavorId ?? form.get(`${id}-flavor`), networkId: target?.networkId ?? form.get(`${id}-network`),
              }))
              save.mutate({ suffix: "/go-live", body: { migrations } })
            }}>
              <p>{limits}</p>
              <p>Clear Start server to hand over stopped. Each copy goes to its original project. You cannot cancel once handover starts.</p>
              {panel.copies.map((m) => <Target key={m.id} copy={m} canListNetworks={allowed("admin:cloud_resource:read")} />)}
              <DialogFooter><Button disabled={busy || checking} type="submit">Go live</Button></DialogFooter>
            </form>
          ))}
          {save.error && <p role="alert" className="text-sm text-destructive-text">{save.error.message}</p>}
        </DialogContent>
      </Dialog>}
    </>
  )
}
