// registryForm.ts: the form state of the container registry's settings (spec.registry, internal/platformlife/registry.go)
// and its price. The form mapping makes no API call. The rules are in model.ts (validate), beside
// the addresses they compare with.
import { emptyIssuer, serviceTLS, type IssuerRef, type ServiceTLS } from "./managedS3Form"

export const REGISTRY_TLS = ["acme-dns-cloudflare", "upload", "issuer"] as const
export type RegistryTLSMode = typeof REGISTRY_TLS[number]
type MirrorSettings = Partial<Record<"enabled" | "docker" | "github" | "quay" | "kubernetes" | "anyPublic" | "anonymous", boolean>> & { max?: number }

export type RegistrySpec = {
  mirrors?: MirrorSettings
  enabled: boolean
  host?: string; address?: string; sizeGiB?: number; defaultQuotaGiB?: number
  portalURL?: string; portalCA?: string
  imageReportClaim?: string
  tls?: ServiceTLS
}
// What a run built or began to (platformlife.RegistryStatus), as far as the page reads it. defaultQuotaGiB: 0 until the
// registry's provider is registered.
export type RegistryStatus = { host: string; address: string; sizeGiB: number; defaultQuotaGiB: number; imageReportClaim?: string; applied?: boolean }

export type RegistryForm = {
  mirrors?: MirrorSettings
  enabled: boolean
  host: string; address: string; sizeGiB: string; quotaGiB: string
  portalURL: string; portalCA: string
  imageReportClaim: string
  tlsMode: RegistryTLSMode; acmeEmail: string; issuerRef: IssuerRef
  price?: string // per GB-month, as typed; undefined: not touched, the page shows priceShown
}

// The Cloudflare token of the registry is stored for a saved installation, and only Cloudflare mode needs one.
export const TOKEN_ORDER = "Leave the registry off and save, store the token here, then switch the registry on and save again."

const DEFAULT_QUOTA_GIB = 10 // platformlife.registryQuotaGiB

export function specToRegistryForm(s?: RegistrySpec): RegistryForm {
  return {
    mirrors: s?.mirrors,
    imageReportClaim: s?.imageReportClaim ?? "",
    enabled: s?.enabled === true,
    host: s?.host ?? "", address: s?.address ?? "", sizeGiB: s?.sizeGiB ? String(s.sizeGiB) : "", quotaGiB: String(s?.defaultQuotaGiB || DEFAULT_QUOTA_GIB),
    portalURL: s?.portalURL ?? "", portalCA: s?.portalCA ?? "",
    tlsMode: s?.tls?.mode === "upload" || s?.tls?.mode === "issuer" ? s.tls.mode : "acme-dns-cloudflare",
    acmeEmail: s?.tls?.acmeEmail ?? "", issuerRef: s?.tls?.issuerRef ?? emptyIssuer(),
  }
}

// What a save sends: the stored block as it is while nothing was changed (none where none is stored), so saving another
// setting never touches the registry. The price is no part of the block.
export function registryFormToSpec(f: RegistryForm, prev?: RegistrySpec): RegistrySpec | undefined {
  if (JSON.stringify({ ...f, price: undefined }) === JSON.stringify(specToRegistryForm(prev))) return prev
  const gib = (s: string) => (/^\d+$/.test(s.trim()) ? Number(s.trim()) : undefined) // JSON leaves an undefined key out
  return {
    ...prev, enabled: f.enabled, mirrors: f.mirrors,
    imageReportClaim: f.imageReportClaim.trim() || undefined,
    host: f.host.trim().toLowerCase(), address: f.address.trim(), sizeGiB: gib(f.sizeGiB), defaultQuotaGiB: gib(f.quotaGiB),
    portalURL: f.portalURL.trim(), portalCA: f.portalCA.trim(),
    tls: serviceTLS(f),
  }
}

// Problems of the server's refusal ("spec.registry.address …") on the inputs they are about.
const FIELD: Record<string, string> = { host: "registry-host", address: "registry-address", sizeGiB: "registry-size", defaultQuotaGiB: "registry-quota", portalURL: "registry-portal", portalCA: "registry-ca", imageReportClaim: "registry-reports" }
export const serverRegistryProblems = (problems: string[]) => problems.flatMap((message) => {
  const [, key, sub] = /^spec\.registry\.([a-zA-Z]+)(?:\.([a-zA-Z]+))?/.exec(message) ?? []
  return key ? [{ field: key === "tls" ? (sub === "acmeEmail" ? "registry-email" : sub === "issuerRef" ? "registry-issuer" : "registry-tls") : (FIELD[key] ?? "registry-enabled"), message }] : []
})

// What may not change any more, as platformlife.registryFixed decides it.
export function registryFixed(status?: { registry?: RegistryStatus; volumes?: { component: string }[] }) {
  const st = status?.registry
  return {
    on: !!st,
    size: !!st && (!!st.applied || !!status?.volumes?.some((v) => v.component === "registry")),
    name: (st?.defaultQuotaGiB ?? 0) > 0,
  }
}

// ── The price ─────────────────────────────────────────────────────────────────

type Rule = { name?: string; resourceType?: string; timeUnit?: string; applyMethod?: string; prices?: { attributeName?: string; tiers?: { from?: unknown; to?: unknown; value?: number | string }[] }[]; filters?: unknown[] | null; modifiers?: unknown[] | null }
type Plan = { id: string; name?: string; enabled?: boolean; accessMode?: string; serviceProviders?: { serviceId?: string }[] | null }
export type PlanRule = Rule & { planName: string }
// rules: every rule for the registry in the plans that every customer is billed by; all of them are charged. own: those in
// plans for named billing profiles (access SCOPED). planId: the plan a new price goes into, absent when no plan can take one.
export type RegistryPrice = { planId?: string; planName?: string; rules: PlanRule[]; own: PlanRule[]; currency: string }

export const HOURS = 730 // a month, as the price list counts it (docs/pricing-rate-card.md)

type GetPrice = <T>(path: string) => Promise<T>

export async function readEffectiveBaseCurrency(get: GetPrice): Promise<string> {
  const billing = await get<{ effectiveBaseCurrency?: string } | null>("/admin/billing/configuration/current")
  return billing?.effectiveBaseCurrency ?? ""
}

export async function coveringPricePlans(get: GetPrice, providerId?: string) {
  const plans = await get<Plan[]>("/admin/price-plan")
  return plans.filter((p) => p.enabled && (!p.serviceProviders?.length || p.serviceProviders.some((s) => !!providerId && s.serviceId === providerId)))
}

export async function readPlanRates(get: GetPrice, plans: Plan[], resourceType: string) {
  return (await Promise.all(plans.map(async (p) => (await get<Rule[]>(`/admin/price-plan/${encodeURIComponent(p.id)}/rule`))
    .filter((r) => r.resourceType?.toLowerCase() === resourceType).map((r) => ({ ...r, planName: p.name ?? p.id }))))).flat()
}

// readRegistryPrice looks where the charge looks (registryRates in internal/platform/admin/registryprice.go): in the enabled
// plans for every provider or for the registry's own.
export async function readRegistryPrice(get: GetPrice, providerId?: string): Promise<RegistryPrice> {
  const [covering, currency] = await Promise.all([
    coveringPricePlans(get, providerId),
    readEffectiveBaseCurrency(get).catch(() => ""), // then no price is proposed
  ])
  const publicPlans = covering.filter((p) => p.accessMode === "PUBLIC")
  const [rules, own] = await Promise.all([readPlanRates(get, publicPlans, "registry"), readPlanRates(get, covering.filter((p) => p.accessMode === "SCOPED"), "registry")])
  const first = publicPlans[0]
  return { planId: first?.id, planName: first?.name, rules, own, currency }
}

// The price in the field: what was typed, else 0.10 for a registry that this save turns on. The figure is one in USD, so
// a site that bills in another currency gets an empty field. One that is on without a price stays without one until
// somebody enters it.
export const priceShown = (f: RegistryForm, turnsOn: boolean, info?: RegistryPrice) => f.price ?? (turnsOn && info?.currency === "USD" ? "0.10" : "")
export const priceOK = (s: string) => /^\d{1,9}(\.\d{1,4})?$/.test(s.trim())
export const perHour = (month: string) => (Number(month) / HOURS).toFixed(9).replace(/\.?0+$/, "")

// The rule a price becomes: the one of the price list a new site is given (deploy/seed), with this figure.
export const registryPriceRule = (planId: string, month: string) => ({
  name: "Container registry (per GB)", timeUnit: "hour", resourceType: "registry", pricePlanId: planId, applyMethod: "ADD_TO_TOTAL",
  prices: [{ attributeName: "size_gb", tiers: [{ value: perHour(month) }] }], filters: [], modifiers: [],
})

// An existing rule in words: per GB-month where it is one plain price by the hour, else as the plan's page lists it.
export function ruleText(rule: Rule, currency: string): string {
  const p = rule.prices?.[0], t = p?.tiers?.[0]
  const some = `${rule.filters?.length ? ", only where its filters match" : ""}${rule.modifiers?.length ? ", changed by its modifiers" : ""}`
  if (rule.prices?.length === 1 && p?.attributeName === "size_gb" && p.tiers?.length === 1 && t?.value != null && t.from == null && t.to == null && rule.timeUnit === "hour") {
    return `${t.value} ${currency} per GB-hour, about ${Number((Number(t.value) * HOURS).toFixed(4))} ${currency} per GB-month`.replace(/ {2,}/g, " ") + some
  }
  return `${(rule.prices ?? []).map((x) => `${x.attributeName} at ${x.tiers?.map((t) => t.value).join(", then ")}`).join("; ")} by the ${rule.timeUnit}${some}`
}
