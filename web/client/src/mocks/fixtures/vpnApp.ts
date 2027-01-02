import { shownFields, type AppField, type AppOffer, type VpnCheck } from "@/pages/platform/apps/apps"

const first = "svc-proxmox-1", second = "svc-proxmox-2"
const external = { key: "signIn", equals: ["google", "microsoft", "github", "oidc"] }
const networks: AppField = { type: "networks", key: "networks", label: "Networks people can reach", required: true }
export const vpnOffers: AppOffer[] = [
  {
    name: "vpn-tailscale", group: "vpn", version: "1.0.0", title: "VPN", summary: "Reach selected project networks.", stability: "preview", cloudNameField: "",
    form: [networks, { type: "choice", key: "join", label: "How the router joins your account", options: ["signIn", "key"], default: "signIn", fixed: true },
      { type: "secret", key: "key", label: "Auth key", showIf: { key: "join", equals: "key" }, once: true, fixed: true, required: true },
      { type: "boolean", key: "prepared", label: "Use a prepared account rule", fixed: true, default: false }],
    roles: [{ name: "router", public: false, certificate: false, size: { vcpu: 1, memoryMiB: 1024, diskGiB: 10 } }],
    locations: [{ serviceId: first, ready: true, why: "" }, { serviceId: second, ready: false, why: "Missing image: debian-13" }],
  },
  {
    name: "vpn-headscale", group: "vpn", version: "1.0.0", title: "VPN", summary: "Run your own coordinator.", stability: "preview", cloudNameField: "hostname",
    form: [
      { type: "hostname", key: "hostname", label: "VPN hostname", required: true, fixed: true }, networks,
      { type: "choice", key: "signIn", label: "Sign-in provider", options: ["none", ...external.equals], default: "none", required: true, fixed: true },
      { type: "text", key: "clientId", label: "Client ID", required: true, showIf: external },
      { type: "secret", key: "clientSecret", label: "Client secret", required: true, showIf: external },
      { type: "text", key: "tenant", label: "Tenant ID", required: true, showIf: { key: "signIn", equals: "microsoft" } },
      { type: "url", key: "issuer", label: "Issuer URL", required: true, showIf: { key: "signIn", equals: "oidc" } },
      { type: "domain", key: "hostedDomain", label: "Google hosted domain", showIf: { key: "signIn", equals: "google" } },
      { type: "text", key: "githubOrg", label: "GitHub organization", showIf: { key: "signIn", equals: "github" } },
      { type: "choice", key: "who", label: "Who may join", options: ["list", "domain"], default: "list", required: true, showIf: external },
      { type: "emails", key: "people", label: "Allowed email addresses", required: true, showIf: { key: "who", equals: "list" } },
      { type: "domain", key: "mailDomain", label: "Allowed email domain", required: true, showIf: { key: "who", equals: "domain" } },
      { type: "email", key: "adminEmail", label: "Administrator email", required: true },
      { type: "number", key: "expiryDays", label: "Sign in again after (days)", default: 90, required: true, advanced: true },
    ],
    roles: [{ name: "server", public: true, certificate: true, size: { vcpu: 2, memoryMiB: 2048, diskGiB: 20 } }],
    locations: [{ serviceId: first, ready: false, why: "No routed public IPv4" }, { serviceId: second, ready: true, why: "" }],
  },
]

// The required fields that the page shows for these values and that are empty.
export const headscaleProblems = (values: Record<string, unknown>, cloudName: boolean, keptSecret: boolean) =>
  shownFields(vpnOffers[1].form!, values)
    .filter((f) => f.required && f.type !== "networks" && !f.value && !(cloudName && f.key === "hostname") && !(keptSecret && f.type === "secret"))
    .map((f) => ({ field: f.key, message: "This field is required" }))

export const officeCidrs = ["198.51.100.0/24", "203.0.113.0/24"]

export function vpnCheck(attached: string, networkId: string, values: Record<string, unknown>): VpnCheck {
  return {
    ...(values.hostname && values.signIn && values.signIn !== "none" ? { redirectUri: `https://${values.hostname}/dex/callback` } : {}),
    networks: [{ id: networkId, name: "net-private", cidrs: ["192.0.2.0/24"] }, { id: "res-vpn-office", name: "office", cidrs: officeCidrs }],
    strandedNodes: attached && attached !== "net-vpn-office" ? ["node-b"] : [],
    autoApproverRule: '{"autoApprovers":{"routes":{"192.0.2.0/24":["tag:proxcloud"]}}}',
  }
}

export type VpnHooks = {
  __mockVpnOffers?: string[]
  __mockVpnInstalled?: "ready" | "busy" | "stale-network"
  __mockVpnIsolationOff?: boolean
  __mockHeadscaleReady?: boolean // also at the location that Tailscale is ready at
  __mockHeadscaleInstalled?: "ready" | "no-rule" | "stale-dns"
  __mockNoPublicNetwork?: boolean
  __mockVpnState?: "needs_login" | "needs_device_approval" | "joined" | "stopped"
  __mockVpnPending?: boolean
  __mockVpnBadLink?: boolean
  __mockVpnFirewallOff?: boolean
}
