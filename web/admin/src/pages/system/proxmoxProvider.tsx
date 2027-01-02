// proxmoxProvider.tsx — the form of a `proxmox` provider (its shape: proxmoxForm.ts), shared by the
// Add-provider dialog and the provider detail page so the two can never drift.
//
// config.provider === "proxmox": one Proxmox VE cluster, driven with ONE admin API token;
// tenancy is enforced platform-side (project pool + DB ownership rows). The token secret is
// write-only — the API strips secrets on read, so edits leave it blank to keep the stored one (unless an address is new).

import { useState } from "react"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"
import { Textarea } from "@/components/ui/textarea"
import { apiFetch } from "@/lib/api"
import { authBody, hasNewAddress, replacesGatewayToken, type ProxmoxFormState, type PVEIsolation } from "./proxmoxForm"

const GATEWAY_DOCS = "https://github.com/mutex-solutions/proxcloud/blob/main/docs/cloud-integration.md#networks-with-the-customers-own-gateway"

type PVEAuthResponse = {
  version?: string
  nodes?: { node: string; status: string }[]
  storages?: { storage: string; type: string }[]
  sdnZones?: { zone: string; type: string }[]
  pciMappings?: { id: string }[]
  warnings?: string[]
}

export function ProxmoxProviderForm({
  form, setForm, serviceId, mode = "create", setup = false,
}: {
  form: ProxmoxFormState
  setForm: (f: ProxmoxFormState) => void
  // On the detail page: lets Test reuse the stored secret when the field is blank.
  serviceId?: string
  mode?: "create" | "edit"
  // The Platform setup page: the connection only. It runs the checks itself and sets the network in a later step.
  setup?: boolean
}) {
  const edit = mode === "edit"
  const secretAgain = edit && hasNewAddress(form)
  const [testing, setTesting] = useState(false)
  const [testResult, setTestResult] = useState<string | null>(null)
  const [testError, setTestError] = useState<string | null>(null)
  const [testWarnings, setTestWarnings] = useState<string[]>([])

  const test = async () => {
    setTesting(true)
    setTestResult(null)
    setTestError(null)
    setTestWarnings([])
    try {
      const q = serviceId ? `?externalServiceId=${encodeURIComponent(serviceId)}` : ""
      const res = await apiFetch<PVEAuthResponse>(`/admin/service/proxmox/auth${q}`, {
        method: "POST",
        body: authBody(form),
      })
      setTestWarnings(res.warnings ?? [])
      const nodes = res.nodes?.length ?? 0
      const storages = res.storages?.length ?? 0
      const gpus = res.pciMappings?.length ?? 0
      setTestResult(
        `Proxmox VE ${res.version ?? "?"} — ${nodes} node${nodes === 1 ? "" : "s"}, ${storages} storage${storages === 1 ? "" : "s"}${gpus ? `, ${gpus} PCI mapping${gpus === 1 ? "" : "s"}` : ""}`,
      )
    } catch (e) {
      setTestError(e instanceof Error ? e.message : String(e))
    } finally {
      setTesting(false)
    }
  }

  return (
    <div className="grid gap-4">
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <div className="grid gap-2">
          <Label htmlFor="pve-name">Provider name</Label>
          <Input id="pve-name" value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} placeholder="Proxmox" />
        </div>
        <div className="grid gap-2">
          <Label htmlFor="pve-region">Region</Label>
          <Input id="pve-region" value={form.region} onChange={(e) => setForm({ ...form, region: e.target.value })} placeholder="sg1" disabled={edit} />
          <p className="text-xs text-muted-foreground">One cluster per region. Choose a short key. You cannot change it later.</p>
        </div>
        <div className="grid gap-2">
          <Label htmlFor="pve-display-name">Location display name</Label>
          <Input id="pve-display-name" value={form.displayName} onChange={(e) => setForm({ ...form, displayName: e.target.value })} placeholder={form.region} />
          <p className="text-xs text-muted-foreground">Customers see this label when choosing a location.</p>
        </div>
        <div className="grid gap-2">
          <Label htmlFor="pve-country">Country</Label>
          <Input id="pve-country" value={form.country} onChange={(e) => setForm({ ...form, country: e.target.value })} />
        </div>
      </div>
      <div className="grid gap-2">
        <Label htmlFor="pve-url">API URL</Label>
        <Input id="pve-url" className="font-mono" value={form.apiUrl} onChange={(e) => setForm({ ...form, apiUrl: e.target.value })} placeholder="https://pve1.lab:8006" autoComplete="off" />
      </div>
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <div className="grid gap-2">
          <Label htmlFor="pve-tokenid">API token ID</Label>
          <Input id="pve-tokenid" className="font-mono" value={form.tokenId} onChange={(e) => setForm({ ...form, tokenId: e.target.value })} placeholder="proxcloud@pve!platform" autoComplete="off" />
        </div>
        <div className="grid gap-2">
          <Label htmlFor="pve-secret">Token secret{secretAgain ? " (enter it again for the new API URL)" : edit ? " (blank keeps the stored one)" : ""}</Label>
          <Input id="pve-secret" className="font-mono" type="password" value={form.tokenSecret} onChange={(e) => setForm({ ...form, tokenSecret: e.target.value })} autoComplete="new-password" />
          {edit && replacesGatewayToken(form) ? (
            <p className="text-xs text-muted-foreground">Save also makes a new token for the block volumes of tenant clusters. <span className="font-mono">{form.storedConfig.csiGatewayTokenId}</span> stays in Proxmox: remove it there.</p>
          ) : null}
        </div>
      </div>
      {secretAgain && (
        <div className="grid gap-4 sm:grid-cols-2">
          <div className="grid gap-2">
            <Label htmlFor="pve-media-secret">Kubernetes token secret for customer ISOs (if stored)</Label>
            <Input id="pve-media-secret" type="password" value={form.mediaCAPITokenSecret} onChange={(e) => setForm({ ...form, mediaCAPITokenSecret: e.target.value })} autoComplete="new-password" />
          </div>
          <div className="grid gap-2">
            <Label htmlFor="pve-seed-secret">Seed inventory token secret (if stored)</Label>
            <Input id="pve-seed-secret" type="password" value={form.seedInventoryTokenSecret} onChange={(e) => setForm({ ...form, seedInventoryTokenSecret: e.target.value })} autoComplete="new-password" />
          </div>
        </div>
      )}
      <div className="grid gap-2">
        <Label htmlFor="pve-urls">Other API URLs for failover (other nodes or a VIP, optional)</Label>
        <Textarea id="pve-urls" className="font-mono" rows={2} value={form.apiUrls} onChange={(e) => setForm({ ...form, apiUrls: e.target.value })} placeholder="https://pve2.example:8006" />
      </div>
      <div className="grid gap-2">
        <Label htmlFor="pve-ca">Cluster CA (PEM, /etc/pve/pve-root-ca.pem; needed with several URLs)</Label>
        <Textarea id="pve-ca" className="font-mono" rows={3} value={form.caCert} onChange={(e) => setForm({ ...form, caCert: e.target.value })} placeholder="-----BEGIN CERTIFICATE-----" />
      </div>
      <div className="grid gap-2">
        <Label htmlFor="pve-fp">TLS certificate fingerprint (SHA-256, optional)</Label>
        <Input id="pve-fp" className="font-mono" value={form.fingerprint} onChange={(e) => setForm({ ...form, fingerprint: e.target.value })} placeholder="AA:BB:CC:…" autoComplete="off" />
        <p className="text-xs text-muted-foreground">
          Pin a self-signed cluster cert (<code>pvenode cert info</code> prints it). Empty = system CA.
        </p>
      </div>
      <div className="flex items-center justify-between border p-3">
        <div>
          <Label htmlFor="pve-insecure" className="text-sm font-medium">Skip TLS verification</Label>
          <div className="text-xs text-muted-foreground">Last resort — prefer the fingerprint pin.</div>
        </div>
        <Switch id="pve-insecure" checked={form.insecureTls} onCheckedChange={(on) => setForm({ ...form, insecureTls: on })} />
      </div>
      <div className="grid gap-2">
        <Label htmlFor="pve-pool">Pool prefix</Label>
        <Input id="pve-pool" className="font-mono" value={form.poolPrefix} onChange={(e) => setForm({ ...form, poolPrefix: e.target.value })} placeholder="pc-" />
        <p className="text-xs text-muted-foreground">
          Every project gets one PVE pool (<code>{form.poolPrefix || "pc-"}&lt;projectId&gt;</code>) — the tenancy boundary.
        </p>
      </div>
      {setup ? null : (<>
      <div className="grid gap-2">
        <Label htmlFor="pve-guest-dns">Guest DNS servers (optional)</Label>
        <Textarea id="pve-guest-dns" className="font-mono" rows={2} value={form.guestDns} onChange={(e) => setForm({ ...form, guestDns: e.target.value })} autoComplete="off" />
        <p className="text-xs text-muted-foreground">
          Up to three IPv4 resolver addresses, one per line. Used by new servers and load balancers without DHCP
          when their template has no DNS servers. Leave blank to use the node&apos;s DNS. Choose resolvers reachable
          from tenant networks and from a single load balancer&apos;s public network.
        </p>
      </div>
      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
        <div className="grid gap-2">
          <Label htmlFor="pve-isolation">Tenant network isolation</Label>
          <Select value={form.isolation} onValueChange={(v) => setForm({ ...form, isolation: v as PVEIsolation })}>
            <SelectTrigger id="pve-isolation">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="shared">Shared zone (default)</SelectItem>
              <SelectItem value="evpn-per-project">EVPN zone per project</SelectItem>
            </SelectContent>
          </Select>
          <p className="text-xs text-muted-foreground">
            Both drop cross-tenant traffic with cluster firewall rules inside the network <code>cidrPool</code> (required).
            Needs the nftables <code>proxmox-firewall</code> on every node.
          </p>
        </div>
        <div className="grid gap-2">
          <Label htmlFor="pve-blocked">Networks tenants must not reach</Label>
          <Textarea id="pve-blocked" className="font-mono" rows={2} value={form.blockedCidrs} onChange={(e) => setForm({ ...form, blockedCidrs: e.target.value })} placeholder="192.0.2.0/24" autoComplete="off" />
          <p className="text-xs text-muted-foreground">
            One CIDR per line, on top of the nodes&apos; management networks, which are always blocked. List storage and office networks a server could otherwise reach through an exit node.
          </p>
        </div>
        {form.isolation === "evpn-per-project" ? (
          <div className="grid gap-2">
            <Label htmlFor="pve-evpnctl">EVPN controller</Label>
            <Input id="pve-evpnctl" className="font-mono" value={form.evpnController} onChange={(e) => setForm({ ...form, evpnController: e.target.value })} placeholder="proxcloud" autoComplete="off" />
            <p className="text-xs text-muted-foreground">
              Shared by every project zone. Blank = the default zone&apos;s controller; zone settings (ASN, peers, exit nodes) come from the default zone.
            </p>
          </div>
        ) : null}
      </div>
      <div className="grid gap-2 border p-3">
        <div className="flex items-center gap-2">
          <Checkbox id="pve-customer-gateway" aria-describedby="pve-customer-gateway-help" disabled={form.isolation !== "shared"}
            checked={form.isolation === "shared" && form.customerGateway} onCheckedChange={(on) => setForm({ ...form, customerGateway: on === true })} />
          <Label htmlFor="pve-customer-gateway">Customers may run their own gateway</Label>
        </div>
        <div id="pve-customer-gateway-help" className="grid gap-2 text-xs text-muted-foreground">
          {form.isolation !== "shared" ? <p>Not available with an EVPN zone per project. Choose the shared zone to use it.</p> : null}
          <p>
            A customer can make a network whose router and firewall is their own server, for example OPNsense. Needs an EVPN default zone.
          </p>
          <p className="text-warning-text">
            First run the command below on <strong>every</strong> Proxmox node, and later on each node that joins. Without these node rules
            a customer&apos;s gateway can open a way to the servers of another customer. The portal cannot check that the rules are there.
          </p>
          <code className="break-all">ssh root@NODE &apos;bash -s install&apos; &lt; installer/playbooks/files/proxcloud-gateway-nodes.sh</code>
          <p>
            <a className="underline underline-offset-2 hover:text-foreground" href={GATEWAY_DOCS} target="_blank" rel="noopener noreferrer">
              How to install and check the node rules
            </a>
          </p>
        </div>
      </div>
      <div className="flex items-center gap-3">
        <Button type="button" variant="outline" onClick={() => void test()} disabled={testing || !form.apiUrl.trim() || !form.tokenId.trim() || (!form.tokenSecret.trim() && (!serviceId || secretAgain))}>
          {testing ? "Testing…" : "Test connection"}
        </Button>
        {testResult ? <span className="text-xs text-success-text">{testResult}</span> : null}
        {testError ? <span className="text-xs text-destructive">{testError}</span> : null}
      </div>
      {testWarnings.length ? (
        <ul className="list-disc space-y-1 pl-5 text-xs text-warning-text">
          {testWarnings.map((w) => <li key={w} className="whitespace-pre-line">{w}</li>)}
        </ul>
      ) : null}
      <p className="text-xs text-muted-foreground">
        Use a privilege-separated token with the ProxCloudPlatform role (docs/proxmox-permissions.md);
        Test connection lists any privilege it lacks. Networking zones,
        storage profiles, templates and GPU mappings are configured on the provider detail page after creation.
      </p>
      </>)}
    </div>
  )
}
