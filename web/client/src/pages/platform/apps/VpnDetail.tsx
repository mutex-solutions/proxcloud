import { useLayoutEffect, useRef, useState, useSyncExternalStore } from "react"
import { useQuery } from "@tanstack/react-query"
import { DetailItem, DetailList } from "@/components/detail-list"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { apiFetch, newIdempotencyKey } from "@/lib/api"
import { fmtDateTime } from "@/lib/format"
import { useProject, useProjectInit } from "@/lib/hooks"
import { SIGN_IN_LABELS, appOf, externalSignIn, follow, type AppRead } from "./apps"

const MACHINES = "https://login.tailscale.com/admin/machines"
const SIGN_IN = /^https:\/\/login\.tailscale\.com\/a\/[A-Za-z0-9]{8,64}(?![\s\S])/
const POLL = 5_000
const JOIN = {
  needs_login: "Sign-in needed", needs_device_approval: "Waiting for device approval", joined: "Joined",
  unreachable: "Router unreachable", unknown: "Status unavailable", stopped: "Router stopped",
}
const ROUTE = { approved: "Approved", pending: "Approval pending", unknown: "Unknown" }
const RULE = { ready: "Access rule found", no_rule: "No access rule", unknown: "Unknown" }
const BLOCKED = "Sign-in is unavailable. Check that the VPN is installed and running, and the project is active."
const NO_LINK = "Tailscale sign-in could not be opened. Check that the router can reach Tailscale over the internet, then try again."

type VpnStatus = {
  state: keyof typeof JOIN
  routes: { cidr: string; state: keyof typeof ROUTE }[] | null
  expiry?: { state: "disabled" | "enabled" | "unknown"; at?: string }
  account?: string; machine?: string; nodeId?: string; machinesUrl?: string; canSignIn: boolean
}
type Mode = "open" | "renew" | "without-rule" | "other-account"

function machineLink(url?: string) {
  const ip = url?.startsWith(`${MACHINES}/`) ? url.slice(MACHINES.length + 1) : ""
  const octets = ip.split(".").map(Number)
  return /^100\.(\d{1,3}\.){2}\d{1,3}(?![\s\S])/.test(ip) && octets[1] >= 64 && octets[1] <= 127 && octets.every((n) => n <= 255)
    ? `${MACHINES}/${octets.join(".")}` : MACHINES
}

function expiryText(status?: VpnStatus) {
  if (status?.state !== "joined") return "Unknown"
  if (!status.expiry || status.expiry.state === "disabled") return "Disabled"
  return status.expiry.state === "enabled" && status.expiry.at && Number.isFinite(Date.parse(status.expiry.at))
    ? fmtDateTime(status.expiry.at) : "Unknown"
}

const subscribe = (change: () => void) => {
  document.addEventListener("visibilitychange", change)
  return () => document.removeEventListener("visibilitychange", change)
}
const isVisible = () => document.visibilityState === "visible"

export function VpnDetail({ pid, read, canManage }: { pid: string; read: AppRead; canManage?: boolean }) {
  const vpn = read.vpn!
  const app = appOf(read.resource)
  const project = useProject(pid).project
  const init = useProjectInit(pid).data
  const active = init?.ok === true && (!project?.status || ["ENABLED", "ACTIVE"].includes(project.status))
  const idle = app.installed && (app.status === "RUNNING" || app.status === "FAILED")
  return (
    <section aria-label="VPN" className="grid gap-3 border bg-card p-4 text-sm">
      <h2 className="font-semibold">{vpn.mode === "tailscale" ? "Tailscale" : "Headscale"}</h2>
      {vpn.firewallWarning && <p role="alert">{vpn.firewallWarning} Stop the VPN and ask your operator to restore firewall enforcement.</p>}
      <DetailList>
        <DetailItem label="Applied routes" mono>{vpn.appliedCidrs?.join(", ") || "None"}</DetailItem>
        {vpn.appliedVersion && <DetailItem label="Applied version">{vpn.appliedVersion}</DetailItem>}
      </DetailList>
      {vpn.mode === "headscale" && <HeadscaleAccess read={read} />}
      {vpn.mode === "tailscale" && (active && idle ? <TailscaleStatus pid={pid} id={read.resource.id}
        canManage={canManage === true} canSignIn={vpn.canSignIn} prepared={app.values?.prepared === true} />
        : <p>{!init ? "Checking project status…" : !active ? "Live VPN status is unavailable while this project is inactive." : "Live VPN status is available after the app finishes its run."}</p>)}
    </section>
  )
}

function HeadscaleAccess({ read }: { read: AppRead }) {
  const { values, installed, status } = appOf(read.resource)
  const external = externalSignIn(values?.signIn)
  const callback = `https://${values?.hostname}/dex/callback`
  const policy = read.vpn?.policy ?? []
  return (
    <>
      <DetailList>
        <DetailItem label="Sign-in">{SIGN_IN_LABELS[String(values?.signIn)] ?? "Unknown"}</DetailItem>
        {external && <DetailItem label="Redirect address" mono copy={callback}>{callback}</DetailItem>}
      </DetailList>
      {policy.length > 0 && <div className="grid gap-1">
        <h3 id="vpn-rules" className="font-medium">Access rules</h3>
        <ul aria-labelledby="vpn-rules" className="grid gap-1">
          {policy.map((p) => <li key={p.cidr}><code>{p.cidr}</code>: {RULE[p.state] ?? RULE.unknown}</li>)}
        </ul>
      </div>}
      {policy.some((p) => p.state === "no_rule") && <p>Nobody can reach a network without an access rule. Add one in the Dashboard, under Access Control.</p>}
      {installed && status !== "DELETING" && (read.links.length
        ? <p>{external ? "People you allow open Connect and sign in at your provider." : "Open the Dashboard with the administrator login and create an enrollment key for each person. Connect explains how to join."} The Dashboard always uses the administrator login.</p>
        : <p>Dashboard and Connect are hidden until the portal sees that <code className="wrap-anywhere">{String(values?.hostname ?? "")}</code> points only to this VPN. If you manage the record yourself, make it a DNS-only A record without a proxy.</p>)}
      {external && <p className="text-muted-foreground">To end somebody's access, change who may join in Settings. Removing them only at the provider does not disconnect their devices. Remove devices that joined with a key in the Dashboard.</p>}
      <p className="text-muted-foreground">There is no backup of this VPN. If its server is lost, its devices and policy are lost: delete the VPN, install it again and enroll every device again.</p>
    </>
  )
}

function TailscaleStatus({ pid, id, canManage, canSignIn, prepared }: {
  pid: string; id: string; canManage: boolean; canSignIn: boolean; prepared: boolean
}) {
  const visible = useSyncExternalStore(subscribe, isVisible)
  const path = `/project/${pid}/apps/${id}/vpn`
  const [message, setMessage] = useState("")
  const [pending, setPending] = useState(false)
  const [confirmNode, setConfirmNode] = useState<string>()
  const [changedAt, setChangedAt] = useState(0)
  const [droppedRule, setDroppedRule] = useState(false)
  const popup = useRef<Window | null>(null)
  useLayoutEffect(() => () => { popup.current?.close(); popup.current = null }, [canManage, canSignIn])

  const query = useQuery({
    queryKey: ["vpn-status", pid, id, canManage],
    queryFn: async (): Promise<VpnStatus> => {
      const { state, routes, expiry, account, machine, nodeId, machinesUrl, canSignIn } = await apiFetch<VpnStatus>(`${path}/status`)
      return { state, routes: routes?.map(({ cidr, state }) => ({ cidr, state })) ?? [], expiry: expiry && { state: expiry.state, at: expiry.at },
        account, machine, nodeId: canManage ? nodeId : undefined, machinesUrl: machineLink(machinesUrl), canSignIn }
    },
    enabled: (q) => visible || q.state.status !== "pending",
    staleTime: POLL,
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    refetchInterval: (q) => {
      if (!visible || q.state.status !== "success") return false
      const s = q.state.data
      return changedAt > q.state.dataUpdatedAt || s?.state === "needs_login" || s?.state === "needs_device_approval" ||
        s?.state === "joined" && s.routes?.some((r) => r.state === "pending") ? POLL : false
    },
  })
  const status = !query.isError && query.dataUpdatedAt >= changedAt ? query.data : undefined
  const allowed = canManage && canSignIn && status?.canSignIn === true
  const signIn = async (mode: Mode, expectedNodeId?: string) => {
    if (!allowed || pending || popup.current || (mode === "other-account" && (!expectedNodeId || status?.nodeId !== expectedNodeId))) return
    setMessage("")
    // Reserve the tab during the click, before the API wait can consume browser activation.
    const tab = window.open("about:blank", "_blank")
    if (!tab) return setMessage("Allow pop-ups from this console, then try signing in again.")
    tab.opener = null
    popup.current = tab
    setPending(true)
    setConfirmNode(undefined)
    try {
      const answer = await apiFetch<{ url: string }>(`${path}/sign-in`, {
        method: "POST", body: { mode, operationId: newIdempotencyKey(), expectedNodeId },
      })
      if (popup.current !== tab) return
      if (typeof answer?.url !== "string" || !SIGN_IN.test(answer.url)) return setMessage(NO_LINK)
      if (mode === "without-rule") setDroppedRule(true)
      if (tab.closed) return setMessage("The sign-in tab was closed. Open sign-in again to continue.")
      follow(tab, answer.url)
      popup.current = null
    } catch {
      if (popup.current === tab) setMessage(NO_LINK)
    } finally {
      if (mode === "other-account") setChangedAt(Date.now())
      if (popup.current === tab) { tab.close(); popup.current = null }
      setPending(false)
    }
  }

  return (
    <>
      <DetailList>
        <DetailItem label="Device"><span role="status">{status ? JOIN[status.state] ?? JOIN.unknown : query.isPending ? "Checking status…" : JOIN.unknown}</span></DetailItem>
        {status?.account && <DetailItem label="Account">{status.account}</DetailItem>}
        {status?.machine && <DetailItem label="Machine">{status.machine}</DetailItem>}
        <DetailItem label="Key expiry">{expiryText(status)}</DetailItem>
      </DetailList>
      {!!status?.routes?.length && <ul aria-label="Route approval" className="grid gap-1">
        {status.routes.map((r) => <li key={r.cidr}><code>{r.cidr}</code>: {ROUTE[r.state] ?? ROUTE.unknown}</li>)}
      </ul>}
      <p className="text-muted-foreground">Approve the device and subnet routes in Tailscale. An approved route does not mean your tailnet policy allows traffic. Review key expiry there; if the router expires, sign in again here.</p>
      <a className="w-fit underline" href={status?.machinesUrl ?? MACHINES} target="_blank" rel="noopener noreferrer">Manage devices in Tailscale</a>
      {allowed && <div className="flex flex-wrap gap-2">
        {status?.state === "needs_login" && <>
          <Button size="sm" disabled={pending} onClick={() => void signIn("open")}>Sign in at Tailscale</Button>
          <Button size="sm" variant="outline" disabled={pending} onClick={() => void signIn("renew")}>Renew sign-in link</Button>
          {prepared && !droppedRule && <Button size="sm" variant="outline" disabled={pending} onClick={() => void signIn("without-rule")}>Sign in without the prepared rule</Button>}
        </>}
        {status?.state === "joined" && status.nodeId && <Button size="sm" variant="outline" disabled={pending} onClick={() => setConfirmNode(status.nodeId)}>Use another account</Button>}
      </div>}
      {canManage && !query.isPending && !allowed && status?.state !== "needs_device_approval" && !message && <p>{BLOCKED}</p>}
      {message && <p role="alert">{message}</p>}
      {confirmNode && allowed && status?.nodeId === confirmNode && <Dialog open onOpenChange={(open) => !open && setConfirmNode(undefined)}>
        <DialogContent>
          <DialogHeader><DialogTitle>Use another Tailscale account?</DialogTitle>
            <DialogDescription>This signs the router out now and interrupts access. Remove the old device yourself in Tailscale after switching accounts.</DialogDescription></DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setConfirmNode(undefined)}>Cancel</Button>
            <Button onClick={() => void signIn("other-account", confirmNode)}>Sign out and switch account</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>}
    </>
  )
}
