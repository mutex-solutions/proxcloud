import { coveringPricePlans, HOURS, perHour, priceOK, readPlanRates, type PlanRule } from "./registryForm"

export async function readVaultPrice(get: <T>(path: string) => Promise<T>, providerId?: string) {
  const plans = (await coveringPricePlans(get, providerId)).filter((p) => p.accessMode === "PUBLIC")
  return { plan: plans[0] as typeof plans[number] | undefined, rules: await readPlanRates(get, plans, "vault") }
}

const attributes = ["secret_count", "key_count"] as const

export function vaultPriceRule(planId: string, secretMonth: string, keyMonth: string) {
  const months = [secretMonth, keyMonth]
  if (!planId || !months.every(priceOK)) return
  return {
    name: "Managed Vault (per secret and key)", pricePlanId: planId, resourceType: "vault", timeUnit: "hour", applyMethod: "ADD_TO_TOTAL",
    prices: attributes.map((attributeName, i) => ({ attributeName, tiers: [{ value: perHour(months[i]) }] })),
    filters: [], modifiers: [],
  }
}

export function vaultMonthlyRates(rule: PlanRule) {
  if (rule.resourceType !== "vault" || rule.timeUnit !== "hour" || rule.applyMethod !== "ADD_TO_TOTAL" ||
      rule.prices?.length !== 2 || rule.filters?.length || rule.modifiers?.length) return
  const monthly = attributes.map((attr) => {
    const tiers = rule.prices?.find((p) => p.attributeName === attr)?.tiers
    const t = tiers?.[0]
    const value = t?.value
    if (tiers?.length !== 1 || !t || t.from != null || t.to != null || value == null || String(value).trim() === "") return
    const rate = Number(value)
    if (Number.isFinite(rate) && rate >= 0) return Number((rate * HOURS).toPrecision(6))
  })
  const [secret, key] = monthly
  if (secret !== undefined && key !== undefined) return { secret, key }
}
