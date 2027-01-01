// NetworkPeering.tsx: the operator's card for connections between private networks of customers (docs/api.md, "Network
// peering of a location"). The part about other locations shows only when the API answers with "gateways".
import { useEffect, useState } from "react"
import { useIsMutating, useMutation, useQuery } from "@tanstack/react-query"
import { Link } from "react-router-dom"
import { Alert, AlertDescription } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Switch } from "@/components/ui/switch"
import { apiFetch } from "@/lib/api"
import { hasPermission, useAdminMe } from "@/lib/auth"
import { timeAgo } from "@/lib/format"
import { CopyBlock, ErrorNote, LINK } from "@/pages/setup/common"

const GUIDE = "https://github.com/mutex-solutions/proxcloud/blob/main/docs/cloud-integration.md#remove-or-change-a-tunnel"
const POLL_FOR = 120_000
const NOT_VERIFIED = "Drain status not verified. Wait until it was read again."
const TUNNEL_REFRESH_FAILED = "Change saved. Live tunnel status could not be refreshed."

type Check = { ok: boolean; reason: string }
type Gateway = { node: string; address: string; port: number; draining?: boolean }
type Peer = { serviceId: string; name: string; state: string; reason?: string; where?: string[]; handshakeAt?: string }
type View = {
  enabled: boolean
  providerDisabled?: boolean
  tunnelRefreshFailed?: boolean
  gateway: Gateway | null
  sameLocation: Check
  enforced: Check
  livePeerings: number
  removalErrors?: string[]
  drained: boolean
  gateways?: { node?: string; reason?: string } // the one node that can be the gateway, or why there is none
  publicKey?: string
  tunnelConnections?: number
  peers?: Peer[]
}

const count = (n: number) => `${n} ${n === 1 ? "connection" : "connections"}`
const keyOf = (id: string) => ["es-live", id, "peering"]

export function NetworkPeering({ serviceId, disabled }: { serviceId: string; disabled: boolean }) {
  const { data: me } = useAdminMe()
  const canManage = hasPermission(me?.permissions, "admin:service:manage")
  const path = `/admin/service/${serviceId}/peering`
  // Read again by itself for a while after an action, and no longer than there is something to wait for.
  const [poll, setPoll] = useState<{ until: number; done?: (v: View) => boolean }>({ until: 0 })
  const view = useQuery({
    queryKey: keyOf(serviceId),
    // The signal ends a read that the operator left the page before: the next visit would take its answer for its own.
    queryFn: ({ signal }) => apiFetch<View>(path, { signal }),
    staleTime: 0,
    refetchOnWindowFocus: true,
    refetchInterval: ({ state }) => (Date.now() < poll.until && !(state.status === "success" && state.data && poll.done?.(state.data)) ? 5000 : false),
  })
  const watch = (done?: (v: View) => boolean) => setPoll({ until: Date.now() + POLL_FOR, done })
  // "Drained" clears the way back to an older version, so an answer from the cache, or from before a failed read, does not
  // count. Not isFetching: without a network the read is paused.
  const verified = view.fetchStatus === "idle" && !view.error
  // One change at a time on the whole card.
  const busy = useIsMutating({ mutationKey: keyOf(serviceId) }) > 0
  const turn = useMutation({
    mutationKey: keyOf(serviceId),
    mutationFn: (enabled: boolean) => apiFetch<View>(path, { method: "PUT", body: { enabled } }),
    onSettled: () => view.refetch(),
  })
  const drain = useMutation({
    mutationKey: keyOf(serviceId),
    mutationFn: () => apiFetch<View>(`${path}/drain`, { method: "POST", body: { scope: "all" } }),
    onSuccess: () => { turn.reset(); watch((v) => v.drained) },
    onSettled: () => view.refetch(),
  })

  const unread = view.error ? (
    <p role="alert" className="text-sm">
      Could not read the network connections of this location{view.data ? ". What is shown may be old" : ""}.{" "}
      <Button variant="outline" size="sm" onClick={() => void view.refetch()}>Try again</Button>
    </p>
  ) : null
  const v = view.data
  if (!v) return unread ? <div className="mb-4">{unread}</div> : null

  const live = v.livePeerings
  const providerDisabled = v.providerDisabled ?? disabled
  const notInForce = !v.enforced.ok && live > 0
  const reasons = [v.sameLocation, ...(notInForce ? [] : [v.enforced])].filter((c) => !c.ok).map((c) => c.reason)
  const endAll = () => {
    if (window.confirm(`End ${count(live)} of customers at this location and switch this off? Their networks no longer reach each other. Nothing comes back by itself: customers have to connect again.`)) drain.mutate()
  }
  return (
    <Card role="region" aria-label="Network connections" className="mb-4">
      <CardHeader className="border-b">
        <CardTitle className="text-base">Network connections between projects and locations</CardTitle>
      </CardHeader>
      <CardContent className="grid grid-cols-1 gap-3 text-sm break-words">
        {unread}
        <div className="flex items-center gap-2">
          <Switch id="network-peering" checked={v.enabled} onCheckedChange={(on) => { drain.reset(); turn.mutate(on) }}
            disabled={!canManage || busy || (!v.enabled && (providerDisabled || reasons.length > 0 || notInForce))} />
          <Label htmlFor="network-peering">Enable network peering at this location</Label>
        </div>
        {providerDisabled ? <p className="text-warning-text">This provider is disabled. Customers cannot start new peerings here.</p> : null}
        {reasons.map((r) => <p key={r} className="text-warning-text">This location cannot connect networks now: {r}</p>)}
        {notInForce ? (
          <Alert variant="destructive"><AlertDescription>
            <p>The rules of this location are not in force. Connections cannot be confirmed or ended until this is repaired.</p>
            <p>{v.enforced.reason}</p>
          </AlertDescription></Alert>
        ) : null}
        <p role="status">
          {v.enabled ? `Live: ${count(live)}.`
            : !v.drained ? `Closing: ${count(live)} left.`
              : verified ? "Drained: no connection is left." : NOT_VERIFIED}
        </p>
        {v.removalErrors?.length ? (
          <Alert variant="destructive"><AlertDescription>
            <p>Some connections could not be closed. The portal retries every minute.</p>
            {v.removalErrors.map((reason) => <p key={reason} className="whitespace-pre-line">{reason}</p>)}
          </AlertDescription></Alert>
        ) : null}
        {!verified && (turn.data?.tunnelRefreshFailed || drain.data?.tunnelRefreshFailed) ? <p role="status">{TUNNEL_REFRESH_FAILED}</p> : null}
        <ErrorNote title={turn.variables ? "Not switched on" : "Not switched off"} error={turn.error} />
        <ErrorNote title="The connections were not ended" error={drain.error} />
        {canManage && live > 0 && (v.enabled ? providerDisabled || (turn.variables === false && turn.isError) : !v.drained) ? (
          <Button variant="outline" className="justify-self-start" disabled={busy} onClick={endAll}>{v.enabled ? "End all and switch off" : "End all again"}</Button>
        ) : null}
        <p className="text-xs text-muted-foreground">
          Before you go back to an older version of the portal, switch this off at every location, end all connections there, and wait until each
          location says &quot;Drained&quot;.
        </p>
        {v.gateways && (v.peers?.length || v.gateway) ? (
          <OtherLocations serviceId={serviceId} path={path} v={v} verified={verified} canManage={canManage} busy={busy} refresh={() => view.refetch()} watch={watch} />
        ) : null}
      </CardContent>
    </Card>
  )
}

function OtherLocations({ serviceId, path, v, verified, canManage, busy, refresh, watch }: {
  serviceId: string; path: string; v: View; verified: boolean; canManage: boolean; busy: boolean; refresh: () => Promise<unknown>
  watch: (done?: (v: View) => boolean) => void
}) {
  const mutationKey = keyOf(serviceId)
  const [address, setAddress] = useState("")
  const [port, setPort] = useState("51820")
  // Held by this component only, and asked for again with each click: it names the peers and keys of that moment.
  const command = useMutation({
    mutationKey,
    mutationFn: () => apiFetch<{ script: string; complete: boolean }>(`${path}/command`, { method: "POST", body: {} }),
  })
  // A command of another gateway or other peers takes the peers it does not name off the node, so it goes with the first
  // answer that differs, also while it is still being made. A handshake is not a difference.
  const made = JSON.stringify([v.gateway, v.peers?.map((p) => [p.serviceId, p.state, p.reason, p.where])])
  const dropCommand = command.reset
  useEffect(() => dropCommand(), [dropCommand, made])
  const save = useMutation({
    mutationKey,
    // Without "enabled": this page may be old, and the switch another operator turned off since must stay off.
    mutationFn: (gateway: Omit<Gateway, "draining"> | null) => apiFetch<View>(path, { method: "PUT", body: { gateway } }),
    onSuccess: dropCommand,
    onSettled: refresh,
  })
  const drain = useMutation({
    mutationKey,
    mutationFn: () => apiFetch<View>(`${path}/drain`, { method: "POST", body: { scope: "locations" } }),
    onSuccess: () => watch((v) => !!v.gateway?.draining && v.tunnelConnections === 0),
    onSettled: refresh,
  })
  const apply = useMutation({
    mutationKey,
    mutationFn: () => apiFetch(`${path}/apply`, { method: "POST", body: {} }),
    onSuccess: () => watch(),
    onSettled: refresh,
  })

  const g = v.gateway
  const node = v.gateways?.node
  const between = v.tunnelConnections ?? 0
  const peers = v.peers ?? []
  return (
    <section aria-label="Other locations" className="grid gap-3 border-t pt-4">
      <h3 className="font-semibold">Other locations</h3>
      <p className="text-muted-foreground">
        An encrypted tunnel joins this location to the others. A single node carries this traffic: when it is down, connections between locations are
        down.
      </p>

      {g ? (
        <>
          <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1">
            <dt className="text-muted-foreground">Gateway node</dt><dd className="font-mono">{g.node}</dd>
            <dt className="text-muted-foreground">IPv4 address</dt><dd className="font-mono">{g.address}</dd>
            <dt className="text-muted-foreground">UDP port</dt><dd className="font-mono">{g.port}</dd>
            <dt className="text-muted-foreground">Public key</dt><dd className="font-mono break-all">{v.publicKey || "None yet: the first run of the command makes it"}</dd>
          </dl>
          {node !== g.node ? <p className="text-warning-text">This node cannot be the gateway now: {v.gateways?.reason || `the exit node is ${node}.`}</p> : null}
          <p role="status">
            {!g.draining ? `Live between locations: ${count(between)}.`
              : between > 0 ? `Closing: ${count(between)} between locations left.`
                : verified ? "No connection between locations is left, and no new one is accepted." : NOT_VERIFIED}
          </p>
          <p className="text-xs text-muted-foreground">
            To change it: end the connections between locations, remove the tunnel from the node, press Apply, then take the gateway away here.{" "}
            <a href={GUIDE} target="_blank" rel="noreferrer" className="underline underline-offset-4">How to remove or change a tunnel</a>
          </p>
          {canManage ? (
            <div className="flex flex-wrap gap-2">
              <Button variant="outline" disabled={busy} onClick={() => {
                if (window.confirm(`End ${count(between)} between this location and others, and accept no new ones? Nothing comes back by itself: customers have to connect again.`)) drain.mutate()
              }}>End connections between locations</Button>
              {g.draining ? <Button variant="outline" disabled={busy} onClick={() => save.mutate({ node: g.node, address: g.address, port: g.port })}>Accept connections again</Button> : null}
              <Button variant="outline" disabled={busy} onClick={() => save.mutate(null)}>Take the gateway away</Button>
            </div>
          ) : null}
        </>
      ) : !node ? (
        <p className="text-warning-text">No node here can be the gateway: {v.gateways?.reason}</p>
      ) : canManage ? (
        <form className="grid gap-3" onSubmit={(e) => { e.preventDefault(); save.mutate({ node, address: address.trim(), port: Number(port) }) }}>
          <p>Gateway node: <span className="font-mono">{node}</span></p>
          <div className="flex flex-wrap gap-3">
            <div className="grid content-start gap-1.5">
              <Label htmlFor="peering-address">IPv4 address</Label>
              <Input id="peering-address" className="font-mono" autoComplete="off" required pattern="\s*\d{1,3}(\.\d{1,3}){3}\s*" title="An IPv4 address"
                aria-describedby="peering-address-hint" value={address} onChange={(e) => setAddress(e.target.value)} />
              <p id="peering-address-hint" className="text-xs text-muted-foreground">As the other locations see it, normally the public one.</p>
            </div>
            <div className="grid content-start gap-1.5">
              <Label htmlFor="peering-port">UDP port</Label>
              <Input id="peering-port" className="font-mono" type="number" required min={1} max={65535} value={port} onChange={(e) => setPort(e.target.value)} />
            </div>
          </div>
          <Button type="submit" className="justify-self-start" disabled={busy}>Save gateway</Button>
        </form>
      ) : <p>Gateway node: <span className="font-mono">{node}</span>, not set up yet.</p>}
      {!verified && (save.data?.tunnelRefreshFailed || drain.data?.tunnelRefreshFailed) ? <p role="status">{TUNNEL_REFRESH_FAILED}</p> : null}
      <ErrorNote title={save.variables === null ? "The gateway was not taken away" : "The gateway was not saved"} error={save.error} />
      <ErrorNote title="The connections between locations were not ended" error={drain.error} />

      {peers.length ? (
        <ul aria-label="State of the other locations" className="border-y">
          {peers.map((p) => (
            <li key={p.serviceId} className="grid gap-1 border-b py-2 last:border-b-0 sm:grid-cols-[12rem_minmax(0,1fr)]">
              <PlaceLink id={p.serviceId} name={p.name} />
              <PeerState p={p} here={serviceId} ready={!!g} />
            </li>
          ))}
        </ul>
      ) : null}

      {g && canManage ? (
        <>
          <div className="flex flex-wrap gap-2">
            <Button variant="outline" disabled={busy} onClick={() => command.mutate()}>{command.isPending ? "Making…" : "Show command"}</Button>
            <Button variant="outline" disabled={busy} onClick={() => apply.mutate()}>{apply.isPending ? "Applying, this can take minutes…" : "Apply"}</Button>
          </div>
          <p className="text-xs text-muted-foreground">
            Apply reloads the network configuration of this location, as each network change does. The portal cannot read the guard on the node, which
            keeps this traffic inside the tunnel: to check it, press Show command and run the new command.
          </p>
          <ErrorNote title="There is no command" error={command.error} />
          <ErrorNote title="Not applied" error={apply.error} />
          {command.data ? (
            <div role="group" aria-label="Gateway command" className="grid min-w-0 gap-2">
              <p>Run this as root on the node <span className="font-mono">{g.node}</span>. {command.data.complete ? "Then press Apply." : null}</p>
              {command.data.complete ? null : <p className="text-warning-text">Run it here and at the other location, then come back and run it once more.</p>}
              <CopyBlock text={command.data.script} label="gateway command" />
            </div>
          ) : null}
        </>
      ) : null}
    </section>
  )
}

function PlaceLink({ id, name }: { id: string; name?: string }) {
  return <Link to={`/system/cloud-providers/${id}`} className={LINK}>{name || id}</Link>
}

// What the API read at both ends, in words, and what the operator does next.
function PeerState({ p, here, ready }: { p: Peer; here: string; ready: boolean }) {
  const there = <PlaceLink id={p.serviceId} name={p.name} />
  const places = p.where ?? []
  const where = places.includes(here)
    ? places.includes(p.serviceId) ? <>here and at {there}</> : <>here</>
    : <>at {there}</>
  const states: Record<string, [string, React.ReactNode]> = {
    not_set_up: ready ? ["Not set up there", <>Save a gateway at {there}.</>] : ["Not set up", <>Save a gateway here and at {there}.</>],
    overlap: ["The address ranges overlap", <>These two locations cannot be connected.</>],
    command_needed: ["Run the command", <>Run it {where}.</>],
    apply_needed: ["Press Apply", <>Press it {where}.</>],
    connected: [`Connected, last seen ${timeAgo(p.handshakeAt)}`, null],
    no_answer: ["No answer", <>Check the public address, the UDP port in the firewalls in front of both nodes, and port forwarding. One location must
      be reachable from the other. There is no relay.</>],
  }
  const [label, step] = states[p.state] ?? [p.state, null]
  return (
    <div className="grid min-w-0 gap-1">
      <p className="font-medium">{label}</p>
      {p.reason ? <p>{p.reason}</p> : null}
      {step ? <p className="text-muted-foreground">{step}</p> : null}
    </div>
  )
}
