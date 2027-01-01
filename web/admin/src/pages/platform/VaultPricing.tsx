import { useId, useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Link } from "react-router-dom"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { apiFetch } from "@/lib/api"
import { useAdminMe } from "@/lib/auth"
import { hasPermission } from "@/lib/permissions"
import { readEffectiveBaseCurrency } from "./registryForm"
import { readVaultPrice, vaultMonthlyRates, vaultPriceRule } from "./vaultPrice"

const CHARGE_GUIDE = "https://github.com/mutex-solutions/proxcloud/blob/main/docs/managed-vault.md#4-publish-price-and-attach"

export function VaultPricing({ providerId, canManage, metering }: { providerId?: string; canManage: boolean; metering?: boolean }) {
  const { data: me } = useAdminMe()
  const permissions = me?.permissions ?? []
  const canRead = hasPermission(permissions, "admin:price_plan:read")
  const canWrite = canManage && hasPermission(permissions, "admin:price_plan:manage")
  const canReadCurrency = hasPermission(permissions, "admin:billing_config:read")
  const id = useId()
  const [secretMonth, setSecretMonth] = useState("")
  const [keyMonth, setKeyMonth] = useState("")
  const qc = useQueryClient()
  const queryKey = ["vault-public-price", providerId]
  const price = useQuery({ queryKey, queryFn: () => readVaultPrice(apiFetch, providerId), enabled: canRead, retry: false })
  const billing = useQuery({ queryKey: ["vault-price-currency"], queryFn: () => readEffectiveBaseCurrency(apiFetch), enabled: canRead && canReadCurrency, retry: false })
  const currency = canReadCurrency && billing.data || "billing currency"
  const create = useMutation({
    mutationKey: queryKey,
    mutationFn: async (rule: NonNullable<ReturnType<typeof vaultPriceRule>>) => {
      const current = await readVaultPrice(apiFetch, providerId)
      if (current.plan?.id !== rule.pricePlanId || current.rules.length) throw new Error("The applicable price plans changed. Review the current rate before trying again.")
      await apiFetch("/admin/price-plan/rule", { method: "POST", body: rule })
    },
    retry: false,
    onSettled: () => qc.invalidateQueries({ queryKey: ["vault-public-price"] }),
  })
  const plan = price.data?.plan
  const rules = price.data?.rules ?? []
  const rule = plan && vaultPriceRule(plan.id, secretMonth, keyMonth)
  const monthly = rules.length === 1 ? vaultMonthlyRates(rules[0]) : undefined

  return <section className="space-y-3" aria-labelledby={`${id}-title`}>
    <h3 id={`${id}-title`} className="font-semibold">Managed Vault pricing</h3>
    {metering === false && <p role="note"><strong>Vault usage is not charged.</strong> This portal does not record it, whatever the rate says. To charge, set <code>PROXCLOUD_VAULT_METERING_ENABLED=true</code> on the API. It needs native billing, the job scheduler and the maintenance jobs. <a href={CHARGE_GUIDE} target="_blank" rel="noreferrer" className="underline underline-offset-4">How to turn it on</a></p>}
    {!canRead ? <p>Viewing Vault rates requires price-plan read permission.</p> : price.isError ? <>
      <p role="alert">Could not read the applicable price plans.</p>
      <Button type="button" variant="outline" onClick={() => void price.refetch()}>Read rates again</Button>
    </> : price.isPending ? <p role="status">Reading public price plans…</p> : rules.length ? <>
      {monthly ? <p>{rules[0].name ?? "Vault rate"} ({rules[0].planName}): about {monthly.secret} {currency} per secret-month and {monthly.key} {currency} per key-month.</p> :
        <p>Overlapping or invalid Vault rules in {rules.map((r) => r.planName).join(", ")}. Review them before billing can apply a rate.</p>}
      <Link to="/system/price-plans" className="underline underline-offset-4">View price plans</Link>
    </> : <>
      <p>No Vault rate in an applicable public price plan.</p>
      {plan && canWrite && <>
        <p>Add both monthly rates in {currency} to {plan.name ?? plan.id}. Leaving either blank adds no rule. Enter 0 for no charge on that attribute.</p>
        <div className="grid gap-3 sm:grid-cols-2">
          <div><Label htmlFor={`${id}-secret`}>Rate per secret-month</Label>
            <Input id={`${id}-secret`} inputMode="decimal" value={secretMonth} onChange={(e) => setSecretMonth(e.target.value)} placeholder={currency === "USD" ? "0.40" : undefined} /></div>
          <div><Label htmlFor={`${id}-key`}>Rate per key-month</Label>
            <Input id={`${id}-key`} inputMode="decimal" value={keyMonth} onChange={(e) => setKeyMonth(e.target.value)} placeholder={currency === "USD" ? "1.00" : undefined} /></div>
        </div>
        {!rule && secretMonth.trim() && keyMonth.trim() && <p>Enter nonnegative amounts with up to four decimal places.</p>}
        <Button type="button" disabled={!rule || create.isPending || price.isFetching} onClick={() => rule && !qc.isMutating({ mutationKey: queryKey }) && create.mutate(rule)}>Add Vault rate</Button>
      </>}
    </>}
    {create.isError && <p role="alert">Adding the rate was not confirmed. Check the current rates before trying again.</p>}
  </section>
}
