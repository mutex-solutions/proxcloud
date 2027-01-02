// Reverse names (PTR) of public addresses: the switch of each public network, what to ask the providers of the address
// blocks for, and the reverse zones that the portal serves itself. Everything is off until a network is switched on.
import { useEffect, useRef, useState } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { PageHeader } from "@/components/layout/PageHeader"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Skeleton } from "@/components/ui/skeleton"
import { Switch } from "@/components/ui/switch"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { ApiError, apiFetch } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"
import { fmtDateTime, timeAgo } from "@/lib/format"
import { CopyBlock, ErrorNote, LINK } from "@/pages/setup/common"

type Network = {
  serviceId: string; serviceName: string; networkId: string; name: string; cidr: string
  on: boolean; dnsServiceId?: string; names: number; eligible: boolean
}
type Networks = { networks: Network[] | null; dnsServers: { id: string; name: string }[] | null }
// An address with a new wish and an old name to take out has two lines with one id.
type Request = {
  id: string; revision: number; ip: string; action: "SET" | "REMOVE"; name: string; current?: string[] | null
  projectId?: string; projectName?: string; askedAt?: string
}
type RequestGroup = { zone: string; contact?: string; nameServers?: string[] | null; text: string; requests: Request[] }
type AddressNames = { ip: string; names: string[] | null; projectId?: string; projectName?: string }
type Incomplete = { ip: string; message: string }
type Check = {
  holder?: { zone: string; contact?: string; nameServers?: string[] | null; here?: boolean }
  names: AddressNames[] | null; incomplete?: Incomplete[] | null
}
type Zone = {
  id: string; serviceId: string; networkId: string; block: string; zone: string; dnsServiceId: string; dnsServiceName?: string
  state: "WAITING" | "LIVE"; delegated: number; total: number; message?: string; error?: string
  createdAt?: string; liveAt?: string; checkedAt?: string
  text: string; lines: string[] | null; names: AddressNames[] | null
}

const BASE = "/admin/reverse-dns"
const KEY = ["reverse-dns"]
const selectClass = "h-9 w-full min-w-0 border border-input bg-background px-2 text-sm focus-visible:outline-ring disabled:opacity-50"
// Private (RFC 1918) and shared (RFC 6598) addresses.
const PRIVATE = /^(10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.|100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.)/

const networkKey = (n: Network) => `${n.serviceId}/${n.networkId}`
const networkName = (n: Network) => `${n.name || n.networkId} (${n.serviceName || n.serviceId})`

function parseBlock(s: string) {
  const m = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})\/(\d{1,2})$/.exec(s.trim())
  if (!m) return null
  const [a, b, c, d, bits] = m.slice(1).map(Number)
  return Math.max(a, b, c, d) > 255 || bits > 32 ? null : { a, b, c, d, bits }
}

// The blocks that can become a zone: a network up to /24 as it is, a larger one by its /24 parts.
function blocksOf(cidr: string): string[] {
  const p = parseBlock(cidr)
  if (!p || p.bits < 16 || p.bits > 31) return []
  const { a, b, c, d, bits } = p
  if (bits >= 24) return [`${a}.${b}.${c}.${d - (d % 2 ** (32 - bits))}/${bits}`]
  const count = 2 ** (24 - bits)
  return Array.from({ length: count }, (_, i) => `${a}.${b}.${c - (c % count) + i}.0/24`)
}

// The usual name of a block's reverse zone, "" for a block that cannot be one (powerdns.CleanReverseZone). The part of a /24 has the spelling "first-last".
function zoneOf(block: string): string {
  const p = parseBlock(block)
  if (!p || p.bits < 24 || p.bits > 31) return ""
  const size = 2 ** (32 - p.bits), first = p.d - (p.d % size)
  if (p.d !== first) return ""
  return `${p.bits === 24 ? "" : `${first}-${first + size - 1}.`}${p.c}.${p.b}.${p.a}.in-addr.arpa`
}

export default function ReverseDnsPage() {
  const { data: me } = useAdminMe()
  const can = !!me && hasPermission(me.permissions ?? [], "admin:service:manage")
  const networks = useQuery({ queryKey: [...KEY, "networks"], queryFn: () => apiFetch<Networks>(`${BASE}/networks`) })
  return (
    <>
      <PageHeader
        title="Reverse DNS"
        eyebrow="System"
        description="The names that public addresses answer with (PTR records). Mail servers need them: many receivers refuse mail from an address without one."
      />
      <div className="grid grid-cols-1 gap-8">
        {me && !can ? <p className="text-sm text-muted-foreground">Changing anything here needs the permission admin:service:manage.</p> : null}
        <Section id="networks" title="Networks" failed="Could not read the public networks" query={networks}
          hint="Customers can set a reverse name only for addresses of the networks that you switch on.">
          {networks.data ? <NetworkTable data={networks.data} can={can} /> : null}
        </Section>
        <Requests can={can} />
        <Zones data={networks.data} can={can} />
      </div>
    </>
  )
}

function Section({ id, title, hint, failed, query, children }: {
  id: string; title: string; hint: string; failed: string
  query: { isPending: boolean; isFetching: boolean; error: unknown; refetch: () => unknown }; children: React.ReactNode
}) {
  return (
    <section aria-labelledby={`rdns-${id}`} className="grid grid-cols-1 gap-3">
      <h2 id={`rdns-${id}`} className="text-eyebrow">{title}</h2>
      <p className="text-sm text-muted-foreground">{hint}</p>
      {query.isPending ? <Skeleton className="h-24" /> : null}
      {query.error ? (
        <>
          <ErrorNote title={failed} error={query.error} />
          <Button variant="outline" className="justify-self-start" disabled={query.isFetching} onClick={() => void query.refetch()}>Try again</Button>
        </>
      ) : null}
      {children}
    </section>
  )
}

// ── networks ────────────────────────────────────────────────────────────────

function NetworkTable({ data, can }: { data: Networks; can: boolean }) {
  const [changing, setChanging] = useState<Network | null>(null)
  const rows = data.networks ?? []
  return (
    <>
      <Table aria-label="Public networks">
        <TableHeader><TableRow>
          <TableHead>Network</TableHead><TableHead>Reverse names</TableHead><TableHead>Location</TableHead><TableHead>Range</TableHead><TableHead>Names</TableHead>
        </TableRow></TableHeader>
        <TableBody>
          {rows.map((n) => (
            <TableRow key={networkKey(n)}>
              <TableCell className="font-medium whitespace-normal">{n.name || n.networkId}</TableCell>
              {/* Beside the name, so that a phone shows it without scrolling. */}
              <TableCell className="min-w-40 whitespace-normal">
                {/* A network that is on can always be switched off, also when its addresses are no longer fit for it. */}
                {can ? <Switch aria-label={`Reverse names of ${networkName(n)}`} checked={n.on} disabled={!n.eligible && !n.on} onCheckedChange={() => setChanging(n)} />
                  : n.on ? "On" : "Off"}
                {n.eligible ? null : (
                  <p className="text-xs text-muted-foreground">
                    {PRIVATE.test(n.cidr) ? "Addresses of this network are private; reverse names cannot be written by public DNS"
                      : "The portal cannot give these addresses reverse names: they are not public, or another network of this location that is on has them too, or the reverse zone of another network covers them."}
                  </p>
                )}
              </TableCell>
              <TableCell>{n.serviceName || n.serviceId}</TableCell>
              <TableCell className="font-mono">{n.cidr}</TableCell>
              <TableCell>{n.names}</TableCell>
            </TableRow>
          ))}
          {rows.length === 0 ? <TableRow><TableCell colSpan={5} className="whitespace-normal">No location has a public network. Add one under Cloud providers first.</TableCell></TableRow> : null}
        </TableBody>
      </Table>
      {changing ? <SwitchDialog network={changing} dnsServers={data.dnsServers ?? []} close={() => setChanging(null)} /> : null}
    </>
  )
}

function SwitchDialog({ network: n, dnsServers, close }: { network: Network; dnsServers: { id: string; name: string }[]; close: () => void }) {
  const qc = useQueryClient()
  const [dnsServiceId, setDnsServiceId] = useState(n.dnsServiceId ?? "")
  const on = !n.on
  const save = useMutation({
    mutationFn: () => apiFetch(`${BASE}/networks/${encodeURIComponent(n.serviceId)}/${encodeURIComponent(n.networkId)}`, { method: "PUT", body: { on, dnsServiceId } }),
    onSuccess: () => {
      toast.success(on ? "Reverse names switched on" : "Reverse names switched off")
      void qc.invalidateQueries({ queryKey: KEY })
      close()
    },
  })
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !save.isPending) close() }}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Switch reverse names {on ? "on" : "off"}</DialogTitle>
          <DialogDescription>{networkName(n)}, {n.cidr}</DialogDescription>
        </DialogHeader>
        {on ? (
          <>
            <p className="text-sm">
              Customers can then set a reverse name (PTR) for each public address that they hold here. The name must lead to the address
              first. Until you set up a reverse zone for the block, each name becomes a line under Requests that you send to your provider.
            </p>
            {dnsServers.length ? (
              <div className="grid gap-1.5">
                <Label htmlFor="rdns-resolver">DNS provider (optional)</Label>
                <select id="rdns-resolver" className={selectClass} aria-describedby="rdns-resolver-hint" value={dnsServiceId} onChange={(e) => setDnsServiceId(e.target.value)}>
                  <option value="">None</option>
                  {dnsServers.map((s) => <option key={s.id} value={s.id}>{s.name || s.id}</option>)}
                </select>
                <p id="rdns-resolver-hint" className="text-xs text-muted-foreground">The portal asks the resolvers of this provider whether a name is public. With none it asks its usual public resolvers.</p>
              </div>
            ) : null}
          </>
        ) : <p className="text-sm">The names that are set stay, and customers can still remove them. They cannot set new ones.</p>}
        <ErrorNote title="Nothing was changed" error={save.error} />
        <DialogFooter>
          <Button variant="outline" disabled={save.isPending} onClick={close}>Cancel</Button>
          <Button disabled={save.isPending} onClick={() => save.mutate()}>{on ? "Switch on" : "Switch off"}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// ── requests ────────────────────────────────────────────────────────────────

function Requests({ can }: { can: boolean }) {
  const requests = useQuery({ queryKey: [...KEY, "requests"], queryFn: () => apiFetch<RequestGroup[] | null>(`${BASE}/requests`) })
  return (
    <Section id="requests" title="Requests" failed="Could not read the requests" query={requests}
      hint="What to ask your providers for. A line goes by itself when public DNS gives the right answer.">
      {requests.data?.map((g) => <RequestCard key={`${g.zone} ${g.nameServers?.join()}`} group={g} can={can} />)}
      {requests.isSuccess && !requests.data?.length ? <p className="text-sm">Nothing to ask for.</p> : null}
    </Section>
  )
}

function RequestCard({ group: g, can }: { group: RequestGroup; can: boolean }) {
  const qc = useQueryClient()
  const unsent = [...new Map(g.requests.filter((r) => !r.askedAt).map((r) => [r.id, { id: r.id, revision: r.revision }])).values()]
  // The lines can change under the operator, so what is marked is what was copied, not what the page shows by then.
  const [copied, setCopied] = useState<typeof unsent>([])
  const sent = useMutation({
    mutationFn: async (ids: typeof unsent) => {
      let marked = 0
      // The API takes at most 500 at once.
      for (let i = 0; i < ids.length; i += 500) {
        marked += (await apiFetch<unknown[] | null>(`${BASE}/requests/asked`, { method: "POST", body: { ids: ids.slice(i, i + 500) } }))?.length ?? 0
      }
      return marked
    },
    onSuccess: (marked, ids) => {
      setCopied([])
      const changed = ids.length - marked
      if (changed > 0) toast.warning(`${changed} of ${ids.length} changed meanwhile and were not marked. Copy the new text.`)
      else toast.success("Marked as sent")
      return qc.invalidateQueries({ queryKey: [...KEY, "requests"] })
    },
  })
  const title = g.zone || "Blocks without a zone"
  return (
    <section aria-label={`Requests: ${title}`}>
      <Card>
        <CardHeader>
          <CardTitle className="min-w-0 text-base break-all"><h3>{title}</h3></CardTitle>
          <CardDescription className="min-w-0 break-words">
            {g.zone ? <>Contact: {g.contact || "unknown"}. Name servers: {g.nameServers?.join(", ") || "unknown"}.</>
              : "These blocks are not delegated to anybody yet, so no name server can answer for them. Ask the holder of the block at the address registry to delegate it."}
          </CardDescription>
        </CardHeader>
        <CardContent className="grid grid-cols-1 gap-4">
          <CopyBlock label={`text for ${title}`} text={g.text} onCopy={() => setCopied(unsent)} />
          <Table aria-label={`Lines for ${title}`}>
            <TableHeader><TableRow><TableHead>Address</TableHead><TableHead>Ask for</TableHead><TableHead>Answers now</TableHead><TableHead>Project</TableHead><TableHead>Sent</TableHead></TableRow></TableHeader>
            <TableBody>
              {g.requests.map((r) => (
                <TableRow key={`${r.id} ${r.action} ${r.name}`}>
                  <TableCell className="font-mono">{r.ip}</TableCell>
                  <TableCell>{r.action === "REMOVE" ? "Remove" : "Set to"} <span className="font-mono">{r.name}</span></TableCell>
                  <TableCell className="font-mono">{r.current?.join(", ") || "No name"}</TableCell>
                  <TableCell>{r.projectId ? <Link className="underline" to={`/clients/projects/${encodeURIComponent(r.projectId)}`}>{r.projectName || r.projectId}</Link> : "None"}</TableCell>
                  <TableCell title={r.askedAt ? fmtDateTime(r.askedAt) : undefined}>{r.askedAt ? `Sent ${timeAgo(r.askedAt)}` : "Not sent"}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
          <ErrorNote title="Not marked as sent" error={sent.error} />
          {can && unsent.length ? (
            <div className="grid justify-items-start gap-1.5">
              <Button variant="outline" disabled={sent.isPending || !copied.length} onClick={() => sent.mutate(copied)}>Mark as sent</Button>
              <p className="text-xs text-muted-foreground">Copy the whole text first. Only the lines that you copied are marked.</p>
            </div>
          ) : null}
        </CardContent>
      </Card>
    </section>
  )
}

// ── zones ───────────────────────────────────────────────────────────────────

function Zones({ data, can }: { data?: Networks; can: boolean }) {
  // An API without reverse zones answers 404: then this part of the page is not there.
  const zones = useQuery({
    queryKey: [...KEY, "zones"],
    queryFn: () => apiFetch<Zone[] | null>(`${BASE}/zones`).then((z) => z ?? [], (e) => { if (e instanceof ApiError && e.status === 404) return null; throw e }),
  })
  const [adding, setAdding] = useState("") // the network that the steps are open for
  const [created, setCreated] = useState("")
  if (zones.isPending || zones.data === null) return null
  const ready = data?.networks?.filter((n) => n.on && n.eligible) ?? []
  // A network that is switched off meanwhile closes the steps: the block and its answer were only about that network.
  const network = ready.find((n) => networkKey(n) === adding)
  return (
    <Section id="zones" title="Reverse zones" failed="Could not read the reverse zones" query={zones}
      hint="With a reverse zone for a block, the portal writes the names itself, without requests. Your provider delegates the block to your DNS server once.">
      {zones.data?.map((z) => <ZoneCard key={z.id} zone={z} can={can} focus={z.id === created} />)}
      {zones.data && data ? (
        !data.dnsServers?.length ? (
          <p className="text-sm">A reverse zone needs a PowerDNS provider. {can ? <Link className={LINK} to="/system/cloud-providers?add=powerdns">Add provider</Link> : null}</p>
        ) : !can ? (zones.data.length ? null : <p className="text-sm">No reverse zone is set up.</p>)
        : !ready.length ? <p className="text-sm">To set up a reverse zone, switch a public network on first.</p>
        : network ? <NewZone network={network} choose={(n) => setAdding(networkKey(n))} networks={ready} dnsServers={data.dnsServers} taken={zones.data} close={() => setAdding("")} created={(id) => { setCreated(id); setAdding("") }} />
        : (
          <>
            {adding ? <p role="status" className="text-sm">The network that you chose is no longer switched on. Start again with another one.</p> : null}
            <Button className="justify-self-start" onClick={() => setAdding(networkKey(ready[0]))}>Set up a reverse zone</Button>
          </>
        )
      ) : null}
    </Section>
  )
}

// Moves the focus to a heading that came up by an action of the operator.
function useFocus(focus: boolean) {
  const ref = useRef<HTMLHeadingElement>(null)
  useEffect(() => { if (focus) ref.current?.focus() }, [focus])
  return ref
}

function NewZone({ network, choose, networks, dnsServers, taken, close, created }: {
  network: Network; choose: (n: Network) => void; networks: Network[]; dnsServers: { id: string; name: string }[]; taken: Zone[]; close: () => void; created: (id: string) => void
}) {
  const qc = useQueryClient()
  const free = (n: Network) => blocksOf(n.cidr).filter((b) => !taken.some((z) => z.serviceId === n.serviceId && z.block === b))
  const [block, setBlock] = useState(free(network)[0] ?? "")
  const [ownZone, setOwnZone] = useState<string | null>(null)
  const [dnsServiceId, setDnsServiceId] = useState(dnsServers.length === 1 ? dnsServers[0].id : "")
  const zone = ownZone ?? zoneOf(block)
  const body = { block: block.trim(), zone: zone.trim(), dnsServiceId, serviceId: network.serviceId, networkId: network.networkId }

  const look = useMutation({ mutationFn: () => apiFetch<Check>(`${BASE}/zones/check`, { method: "POST", body }) })
  const create = useMutation({
    mutationFn: () => apiFetch<Zone>(`${BASE}/zones`, { method: "POST", body }),
    onSuccess: async (z) => {
      toast.success("Reverse zone created")
      await qc.invalidateQueries({ queryKey: KEY })
      created(z.id)
    },
  })
  const busy = look.isPending || create.isPending
  // An answer is about the values that were sent, so it goes with the first change.
  const changed = () => { look.reset(); create.reset() }
  const start = () => { create.reset(); look.mutate() }

  const refused = create.error instanceof ApiError ? (create.error.details?.incomplete as Incomplete[] | undefined) : undefined
  const incomplete = refused?.length ? refused : look.data?.incomplete ?? []
  return (
    <Card>
      <CardHeader>
        <CardTitle className="text-base"><h3>Set up a reverse zone</h3></CardTitle>
        <CardDescription>1. Choose the block. 2. Check the names that exist. 3. Ask your provider for the delegation. 4. Live.</CardDescription>
      </CardHeader>
      <CardContent className="grid grid-cols-1 gap-6">
        <form onSubmit={(e) => { e.preventDefault(); start() }}>
          <fieldset className="grid min-w-0 gap-4" disabled={busy}>
            <legend className="mb-3 text-sm font-medium">1. Block</legend>
            <div className="grid gap-4 sm:grid-cols-2">
              <div className="grid content-start gap-1.5">
                <Label htmlFor="rdns-network">Network</Label>
                <select id="rdns-network" className={selectClass} value={networkKey(network)} onChange={(e) => {
                  const next = networks.find((n) => networkKey(n) === e.target.value)!
                  choose(next); setBlock(free(next)[0] ?? ""); setOwnZone(null); changed()
                }}>
                  {networks.map((n) => <option key={networkKey(n)} value={networkKey(n)}>{networkName(n)}, {n.cidr}</option>)}
                </select>
              </div>
              <div className="grid content-start gap-1.5">
                <Label htmlFor="rdns-block">Address block</Label>
                <Input id="rdns-block" className="font-mono" autoComplete="off" required list="rdns-blocks" aria-describedby="rdns-block-hint"
                  ref={(el) => el?.setCustomValidity(!block.trim() || zoneOf(block) ? "" : "Enter an IPv4 block from /24 to /31, starting at its first address.")}
                  value={block} onChange={(e) => { setBlock(e.target.value); setOwnZone(null); changed() }} />
                <datalist id="rdns-blocks">{free(network).map((b) => <option key={b} value={b} />)}</datalist>
                <p id="rdns-block-hint" className="text-xs text-muted-foreground">A /24, or the smaller part that your provider gave you, for example {(blocksOf(network.cidr)[0] ?? "192.0.2.0/24").replace(/\/\d+$/, "/27")}.</p>
              </div>
              <div className="grid content-start gap-1.5">
                <Label htmlFor="rdns-dns">DNS provider</Label>
                <select id="rdns-dns" required className={selectClass} value={dnsServiceId} onChange={(e) => { setDnsServiceId(e.target.value); changed() }}>
                  <option value="">Choose…</option>
                  {dnsServers.map((s) => <option key={s.id} value={s.id}>{s.name || s.id}</option>)}
                </select>
              </div>
              <div className="grid content-start gap-1.5">
                <Label htmlFor="rdns-zone">Zone name</Label>
                <Input id="rdns-zone" className="font-mono" autoComplete="off" required aria-describedby="rdns-zone-hint"
                  value={zone} onChange={(e) => { setOwnZone(e.target.value); changed() }} />
                <p id="rdns-zone-hint" className="text-xs text-muted-foreground">For a part of a /24, use the spelling your provider gives you.</p>
              </div>
            </div>
            <div className="flex flex-wrap gap-2">
              <Button type="submit">{look.isPending ? "Looking, this can take half a minute…" : "Look"}</Button>
              <Button type="button" variant="outline" onClick={close}>Cancel</Button>
            </div>
          </fieldset>
        </form>
        <ErrorNote title="The block could not be looked at" error={look.error} />
        {look.data ? (
          <CheckResult key={look.submittedAt} check={look.data}>
            {incomplete.length ? (
              <Alert variant="destructive">
                <AlertTitle className="line-clamp-none">The zone cannot be created yet</AlertTitle>
                <AlertDescription className="min-w-0">
                  {refused?.length ? <p>{create.error?.message}</p> : null}
                  <p>These addresses gave no clear answer. Their names could be lost, so nothing was made. Clear it up with your provider, then look again.</p>
                  <ul className="list-disc pl-5 break-words">{incomplete.map((i) => <li key={`${i.ip} ${i.message}`}><span className="font-mono">{i.ip}</span>: {i.message}</li>)}</ul>
                </AlertDescription>
              </Alert>
            ) : <ErrorNote title="The zone was not created" error={create.error} />}
            <div className="flex flex-wrap gap-2">
              <Button disabled={busy || incomplete.length > 0} onClick={() => create.mutate()}>{create.isPending ? "Creating, this can take half a minute…" : "Create zone"}</Button>
              {incomplete.length ? <Button variant="outline" disabled={busy} onClick={start}>Look again</Button> : null}
            </div>
          </CheckResult>
        ) : null}
      </CardContent>
    </Card>
  )
}

function CheckResult({ check, children }: { check: Check; children: React.ReactNode }) {
  const heading = useFocus(true)
  const h = check.holder
  return (
    <section aria-labelledby="rdns-step2" className="grid grid-cols-1 gap-4 text-sm">
      <h4 id="rdns-step2" ref={heading} tabIndex={-1} className="font-medium outline-none">2. Names that exist</h4>
      <p className="break-words">
        {h?.here ? "This block is delegated to your DNS server already."
          : h?.zone ? <>Your provider answers for this block now, with the zone <span className="font-mono break-all">{h.zone}</span>. Name servers: {h.nameServers?.join(", ") || "unknown"}. Contact: {h.contact || "unknown"}.</>
          : "No name server answers for this block yet."}
      </p>
      {check.names?.length ? (
        <>
          <p>All of these names go into the new zone. Where a customer holds the address, the name becomes the reverse name that the customer sees and can change.</p>
          <NameTable names={check.names} />
        </>
      ) : <p>No address of this block has a name.</p>}
      {children}
    </section>
  )
}

function NameTable({ names }: { names: AddressNames[] }) {
  return (
    <Table aria-label="Names of the block">
      <TableHeader><TableRow><TableHead>Address</TableHead><TableHead>Names</TableHead><TableHead>Held by</TableHead></TableRow></TableHeader>
      <TableBody>
        {names.map((n) => (
          <TableRow key={n.ip}>
            <TableCell className="font-mono">{n.ip}</TableCell>
            <TableCell className="font-mono">{n.names?.join(", ")}</TableCell>
            <TableCell>{n.projectId ? n.projectName || n.projectId : "No customer"}</TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  )
}

function ZoneCard({ zone: z, can, focus }: { zone: Zone; can: boolean; focus: boolean }) {
  const qc = useQueryClient()
  const heading = useFocus(focus)
  const [deleting, setDeleting] = useState(false)
  const path = `${BASE}/zones/${encodeURIComponent(z.id)}`
  const look = useMutation({
    mutationFn: () => apiFetch<Zone>(`${path}/check`, { method: "POST" }),
    onSuccess: () => qc.invalidateQueries({ queryKey: KEY }),
  })
  const live = z.state === "LIVE"
  return (
    <section aria-label={`Reverse zone ${z.zone}`}>
      <Card>
        <CardHeader>
          <CardTitle className="min-w-0 text-base break-all"><h3 ref={heading} tabIndex={-1} className="outline-none">{z.zone}</h3></CardTitle>
          <CardDescription>Block {z.block} on {z.dnsServiceName || z.dnsServiceId}, made {fmtDateTime(z.createdAt)}</CardDescription>
        </CardHeader>
        <CardContent className="grid grid-cols-1 gap-6 text-sm">
          <div className="grid grid-cols-1 gap-3">
            <h4 className="font-medium">3. Ask for the delegation</h4>
            <p>{live ? "Done. This is what was asked for." : "Send the text to the holder of the block. The lines are for the provider's zone file."}</p>
            <CopyBlock label={`text for ${z.zone}`} text={z.text} />
            <CopyBlock label={`lines for ${z.zone}`} text={(z.lines ?? []).join("\n")} />
          </div>
          <div className="grid grid-cols-1 gap-3">
            <h4 className="font-medium">4. {live ? "Live" : "Waiting for your provider"}</h4>
            <p>
              {z.delegated} of {z.total} addresses delegated here. {z.checkedAt ? `Checked ${timeAgo(z.checkedAt)}.` : "Not checked yet."}
              {live ? " The portal writes the reverse names of this block." : " The portal looks by itself, and the zone goes live when every address is delegated."}
            </p>
            {[z.message, z.error].map((m) => m ? <p key={m} className="break-words text-warning-text">{m}</p> : null)}
            <ErrorNote title="The zone could not be checked" error={look.error} />
            {can ? <Button variant="outline" className="justify-self-start" disabled={look.isPending} onClick={() => look.mutate()}>{look.isPending ? "Checking…" : "Check now"}</Button> : null}
          </div>
          {z.names?.length ? <details><summary className="cursor-pointer">Names in the zone ({z.names.length})</summary><NameTable names={z.names} /></details> : <p>The zone has no names yet.</p>}
          {can ? <Button variant="outline" className="justify-self-start" onClick={() => setDeleting(true)}>Delete zone</Button> : null}
        </CardContent>
      </Card>
      {deleting ? <DeleteZone zone={z} path={path} close={() => setDeleting(false)} /> : null}
    </section>
  )
}

function DeleteZone({ zone: z, path, close }: { zone: Zone; path: string; close: () => void }) {
  const qc = useQueryClient()
  const remove = useMutation({
    mutationFn: () => apiFetch(path, { method: "DELETE" }),
    onSuccess: () => {
      toast.success("Reverse zone deleted")
      void qc.invalidateQueries({ queryKey: KEY })
      close()
    },
  })
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !remove.isPending) close() }}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Delete this reverse zone?</DialogTitle>
          <DialogDescription className="break-all">{z.zone}</DialogDescription>
        </DialogHeader>
        <p className="text-sm">
          This removes the zone and the names of {z.names?.length ?? 0} addresses from your DNS server. Copy node and gateway records to the new provider first,
          move the delegation, then use Check now. Customer names that still need changes become provider requests.
        </p>
        <ErrorNote title="The zone was not deleted" error={remove.error} />
        <DialogFooter>
          <Button variant="outline" disabled={remove.isPending} onClick={close}>Cancel</Button>
          <Button variant="destructive" disabled={remove.isPending} onClick={() => remove.mutate()}>Delete zone</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
