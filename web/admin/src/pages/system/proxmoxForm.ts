// proxmoxForm.ts — the shape of the form in proxmoxProvider.tsx: its empty state, its checks, and what it reads from and
// writes to the stored provider.

import { ApiError, apiFetch, type ReqOpts } from "@/lib/api"

// Only these two 409s ask a question. Retry the exact save once, never a later edit.
export async function saveProvider<T>(path: string, opts: ReqOpts) {
  try {
    return await apiFetch<T>(path, opts)
  } catch (e) {
    if (!(e instanceof ApiError) || e.status !== 409) throw e
    const reason = e.details?.reason
    if (reason !== "overlap" && reason !== "same_cluster") throw e
    const overlap = reason === "overlap"
    const question = overlap ? "These clusters share no switch or route reflector. Save anyway?" : "These are different clusters. Save anyway?"
    if (!window.confirm(`${e.message}\n\n${question}`)) throw e
    const answer = overlap ? { acknowledgeOverlap: true } : { differentCluster: true }
    return apiFetch<T>(path, { ...opts, body: { ...opts.body as object, ...answer } })
  }
}

export type ProxmoxFormState = {
  name: string
  region: string
  displayName: string
  country: string
  apiUrl: string
  tokenId: string
  tokenSecret: string
  mediaCAPITokenSecret: string
  seedInventoryTokenSecret: string
  fingerprint: string
  // Failover: other nodes or a VIP, comma or newline separated, with the cluster CA they all chain to
  apiUrls: string
  caCert: string
  insecureTls: boolean
  poolPrefix: string
  // config.guestDns: optional fallback for new guests on networks without DHCP.
  guestDns: string
  // config.network.isolation / .evpnController — the tenant network isolation model.
  isolation: PVEIsolation
  evpnController: string
  // config.network.blockedCidrs: extra networks tenants must not reach, one CIDR per line.
  blockedCidrs: string
  // config.network.customerGateway: customers may run their own gateway. Only with shared isolation.
  customerGateway: boolean
  // Stored config carried through so Save never wipes keys this form does not own
  // (network, storageProfiles, templates, gpus, overcommit, metrics — later phases' tabs).
  storedConfig: Record<string, any>
}

// "shared": one SDN zone, cluster firewall rules DROP cross-tenant traffic (default, simplest).
// "evpn-per-project": every project gets its own EVPN zone (VRF) on top of the same DROP rules.
export type PVEIsolation = "shared" | "evpn-per-project"

export const emptyProxmoxForm: ProxmoxFormState = {
  name: "",
  region: "pve",
  displayName: "",
  country: "",
  apiUrl: "",
  tokenId: "",
  tokenSecret: "",
  mediaCAPITokenSecret: "",
  seedInventoryTokenSecret: "",
  fingerprint: "",
  apiUrls: "",
  caCert: "",
  insecureTls: false,
  poolPrefix: "pc-",
  guestDns: "",
  isolation: "shared",
  evpnController: "",
  blockedCidrs: "",
  customerGateway: false,
  storedConfig: {},
}

// Older providers may have a single string. Keep it editable instead of losing it or failing to open the form.
export function blockedNetworksText(value: unknown): string {
  if (value === undefined) return ""
  return (Array.isArray(value) ? value : [value]).map((v) => typeof v === "string" ? v : JSON.stringify(v)).join("\n")
}

// proxmoxNetworkConfig merges the form-owned isolation keys into the stored config.network
// (the update route replaces top-level config keys wholesale, so the rest must ride along).
export function proxmoxNetworkConfig(f: ProxmoxFormState) {
  const network: Record<string, any> = { ...((f.storedConfig?.network as Record<string, any>) ?? {}), isolation: f.isolation }
  if (f.isolation === "evpn-per-project" && f.evpnController.trim()) network.evpnController = f.evpnController.trim()
  else delete network.evpnController
  const blocked = f.blockedCidrs.split(/[\s,]+/).filter(Boolean)
  if (blocked.length) network.blockedCidrs = blocked
  else delete network.blockedCidrs
  if (f.customerGateway && f.isolation === "shared") network.customerGateway = true
  else delete network.customerGateway
  return network
}

const origin = (u: string) => {
  try {
    return new URL(u).origin
  } catch {
    return u
  }
}

const addressList = (text: string) => text.split(/[\s,]+/).map((u) => u.replace(/\/+$/, "")).filter(Boolean)

// The API sends a stored token only to the addresses it was entered for, so a new one needs the secret again.
export function hasNewAddress(f: ProxmoxFormState) {
  const { apiUrl, apiUrls } = f.storedConfig
  const stored = [apiUrl, ...(Array.isArray(apiUrls) ? apiUrls : [])].map((u) => origin(String(u ?? "")))
  return addressList(`${f.apiUrl} ${f.apiUrls}`).some((u) => !stored.includes(origin(u)))
}

// The portal made the block volumes token for the stored addresses and nobody can enter it again: a save with a new address
// takes it away, and the portal makes another one after it.
export const replacesGatewayToken = (f: ProxmoxFormState) => !!f.storedConfig.csiGatewayTokenId && hasNewAddress(f)

export const proxmoxFormValid = (f: ProxmoxFormState, requireSecret = true) => {
  const required = [f.name, f.region, f.apiUrl, f.tokenId]
  if (requireSecret || hasNewAddress(f)) required.push(f.tokenSecret)
  return required.every((v) => v.trim() !== "")
}

// Keys this form owns; everything else under config passes through untouched.
const FORM_OWNED_KEYS = ["provider", "region", "regions", "services", "apiUrl", "apiUrls", "caCert", "tokenId", "fingerprint", "insecureTls", "poolPrefix", "guestDns"]

export function proxmoxFormToBody(f: ProxmoxFormState) {
  const region = f.region.trim()
  const passthrough = { ...(f.storedConfig ?? {}) }
  for (const k of FORM_OWNED_KEYS) delete passthrough[k]
  const enabled = { [region]: true }
  const guestDns = f.guestDns.split(/[\s,]+/).filter(Boolean)
  return {
    name: f.name.trim(),
    type: "CLOUD",
    status: "PUBLIC",
    config: {
      ...passthrough,
      provider: "proxmox",
      region,
      regions: {
        ...f.storedConfig.regions,
        [region]: { name: region, ...f.storedConfig.regions?.[region], country: f.country.trim(), displayName: f.displayName.trim() || region },
      },
      // The families a Proxmox cluster serves — enabled directly, no discovery round-trip.
      services: { compute: enabled, network: enabled, volumev3: enabled, image: enabled },
      apiUrl: f.apiUrl.trim().replace(/\/+$/, ""),
      tokenId: f.tokenId.trim(),
      fingerprint: f.fingerprint.trim(),
      apiUrls: addressList(f.apiUrls),
      caCert: f.caCert.trim(),
      insecureTls: f.insecureTls,
      poolPrefix: f.poolPrefix.trim() || "pc-",
      ...(guestDns.length || f.storedConfig.guestDns != null ? { guestDns } : {}),
      network: proxmoxNetworkConfig(f),
      metrics: (f.storedConfig?.metrics as Record<string, any>) ?? { source: "pve" },
    },
    secret: proxmoxSecret(f),
  }
}

export function proxmoxSecret(f: ProxmoxFormState) {
  const secret: Record<string, string> = {}
  if (f.tokenSecret.trim()) secret.tokenSecret = f.tokenSecret.trim()
  // A provider read cannot tell us which secrets remain stored after settings were cleared.
  if (hasNewAddress(f)) {
    if (f.mediaCAPITokenSecret.trim()) secret.mediaCAPITokenSecret = f.mediaCAPITokenSecret.trim()
    if (f.seedInventoryTokenSecret.trim()) secret.seedInventoryTokenSecret = f.seedInventoryTokenSecret.trim()
  }
  return secret
}

const CONNECTION_KEYS = ["apiUrl", "tokenId", "fingerprint", "apiUrls", "caCert", "insecureTls", "poolPrefix"] as const

// The connection keys that were edited. The form shows an unset key as an empty one and trims a certificate: sent back,
// that is a new connection to the API, which then closes ISO installs until the next check.
export function proxmoxConnectionEdits(f: ProxmoxFormState) {
  const now = proxmoxFormToBody(f).config
  const was = proxmoxFormToBody(proxmoxFormFromService({ config: f.storedConfig })).config
  return Object.fromEntries(CONNECTION_KEYS.filter((k) => JSON.stringify(now[k]) !== JSON.stringify(was[k])).map((k) => [k, now[k]]))
}

// The connection-test body for the form's unsaved values: the same mapping as the provider it would save.
export function authBody(f: ProxmoxFormState) {
  const c = proxmoxFormToBody(f).config
  return {
    apiUrl: c.apiUrl, apiUrls: c.apiUrls, tokenId: c.tokenId, tokenSecret: f.tokenSecret.trim(),
    caCert: c.caCert, fingerprint: c.fingerprint, insecureTls: c.insecureTls,
  }
}

export function proxmoxFormFromService(svc: { name?: string; config?: Record<string, any> }): ProxmoxFormState {
  const cfg = svc.config ?? {}
  // Match the region in use on older providers with several keys (providerRegion).
  const names = Object.keys(cfg.regions ?? {}).sort()
  const region = String(cfg.region || names.find((r) => cfg.services?.compute?.[r]) || names[0] || "pve")
  return {
    ...emptyProxmoxForm,
    name: svc.name ?? "",
    region,
    displayName: String(cfg.regions?.[region]?.displayName ?? ""),
    country: String(cfg.regions?.[region]?.country ?? ""),
    apiUrl: String(cfg.apiUrl ?? ""),
    tokenId: String(cfg.tokenId ?? ""),
    tokenSecret: "", // never returned by the API; blank = keep
    fingerprint: String(cfg.fingerprint ?? ""),
    apiUrls: ((cfg.apiUrls as string[]) ?? []).join("\n"),
    caCert: String(cfg.caCert ?? ""),
    insecureTls: !!cfg.insecureTls,
    poolPrefix: String(cfg.poolPrefix ?? "pc-"),
    guestDns: Array.isArray(cfg.guestDns) ? cfg.guestDns.join("\n") : "",
    isolation: cfg.network?.isolation === "evpn-per-project" ? "evpn-per-project" : "shared",
    evpnController: String(cfg.network?.evpnController ?? ""),
    blockedCidrs: blockedNetworksText(cfg.network?.blockedCidrs),
    customerGateway: cfg.network?.customerGateway === true,
    storedConfig: cfg,
  }
}
