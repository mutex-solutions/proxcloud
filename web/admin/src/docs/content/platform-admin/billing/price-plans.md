# Price Plans

A price plan is how ProxCloud knows what to bill. Think of a plan as a bag of pricing rules; each rule prices a single attribute of a single resource type, per unit of time. On a periodic cycle ProxCloud rates every cached cloud resource against whichever plan applies and adds the result to the customer's running bill — pure pay-as-you-go.

## Building a plan

![Current Create price plan dialog filled with synthetic example values](/docs-img/price-plans-create.png)

*Current admin UI captured locally with mock data; no plan was saved.*

Head to **System → Price plans** and create one.

| Field | Meaning |
|---|---|
| Name | An internal label, e.g. `Standard pricing`. |
| Access mode | `PUBLIC` applies by default. `SCOPED` applies only to profiles you assign it to. |
| Enabled | A disabled plan is kept but skipped during rating. |

You can clone an existing plan, which duplicates all of its rules — the fastest way to spin up a customer-specific variant of your standard pricing. A rule saved by an old version with a time unit or a resource type that ProxCloud does not know never bills, and the clone is refused until you correct or delete it; the message names the rule.

If the console loses the reply when you create or clone a plan or add a rule, it closes the form and refreshes the list. **Check the list before trying again.** Clear any search filter and wait for a successful refresh. Names are not unique. Check the plan ID and rule details: two matching rules can charge twice. The console does not remove duplicates left by earlier submissions.

### Which plans charge a customer

Open **Client area → Billing profiles**, choose a profile and open **Price plans**. You can assign enabled `SCOPED` plans. Review the **Include public price plans** setting before assigning one. Profiles created automatically for an organization start with it on. Profiles without a saved setting show it as off. Assigning or removing a plan does not change the switch.

- **No assignments:** enabled public plans apply, even with the switch off.
- **On with assignments:** matching charges from enabled public plans and assigned scoped plans add up. A negotiated rate does not replace the public rate.
- **Off with assignments:** only enabled, assigned scoped plans charge the customer. If none covers a resource, its charge is zero.

To replace public rates, turn the switch off before assigning the negotiated plan. Check coverage first.
New native minute and hour rates on an assigned plan start with the next whole billing unit (immediately if the change is on its boundary). Removing and reassigning a plan starts a new interval; plans that stay selected keep their original starts. An added rule in an already selected plan can still bill missed time. Month fees, usage totals and bill-wide adjustments are not split this way.

Managed Vault can use a single matching rule on an enabled, already assigned legacy scoped plan without a recorded start. It charges only completed hours with matching observations, not earlier usage. Reassigning or re-enabling the plan breaks tariff continuity.

Deleting, disabling or making an assigned plan public can stop charges. Under **System → Price plans**, the console shows how many profiles hold the plan and asks before disabling or deleting it. The admin API returns `409` with that count. To proceed, include `"confirm": true` in the plan update or send `{"confirm": true}` with the delete request.

Confirmation leaves the assigned IDs in place. Missing, disabled and public plans do not count as scoped plans, but their IDs still count as assignments.

## Pricing rules

![Current rule list with synthetic instance, volume and public IPv4 pricing](/docs-img/price-plan-rules.png)

*Example rates are illustrative mock data, not a published rate card.*

![Current Add rule dialog showing instance pricing attribute options](/docs-img/price-plan-rule-create.png)

*Local mock illustration; no rule was submitted.*

Open a plan to work on its rules.

Each rule holds:

| Field | Meaning |
|---|---|
| Name | e.g. `Instance vCPU hourly`. |
| Resource type | The billable resource the rule targets, one of [Resource Types](/docs/platform-admin/billing/resource-types) (letter case is ignored and the listed spelling is stored); any other value is refused. |
| Priced attribute | A numeric or boolean attribute of that resource type. A boolean counts as 0 or 1 — pricing the `existence` attribute charges a flat rate simply for the resource being present. |
| Price | The amount charged per attribute unit, per time unit. |
| Time unit | `minute`, `hour`, or `month`, in lower case; any other value is refused. |

The charge for a single billing tick is:

```
charge = price × attribute value        (per time unit)
```

When a plan carries several rules — or one rule prices several attributes — the amounts add up. To hit a monthly target price, divide by the number of time units in a month: at the defaults a month holds 43,200 minutes or 720 hours, and `month`-based rules are charged once, pro-rated across the remaining days when a resource appears mid-cycle. Those divisors are configurable under **System → Billing configuration → Settings → Time unit limits**.

```
Target: a 2-vCPU / 4 GB instance at ~30 €/month, priced hourly
  vCPU rule:  0.0139 €/h × 2 vCPU × 720 h ≈ 20 €
  RAM rule:   0.0035 €/h × 4 GB  × 720 h ≈ 10 €
```

Rules can also carry filters — applying the price only when a resource attribute meets a condition — plus modifiers, both stored alongside the rule.

The **Usage** action on a rule shows how many open bills it charged and the total it rated on them, in the base currency, before monthly caps, adjustments, discounts and tax: the total can be higher than the bills' lines.

## GPU pricing

Instances expose two GPU attributes derived from the flavor's extra specs
(`pci_passthrough:alias`): `gpu_count` (number of devices) and `gpu_model` (the alias,
e.g. `nvidia-a6000` — the same name the provider's GPU capacity tab and project GPU quotas
use). Price GPU flavors per model with one rule each:

```
Rule "GPU — nvidia-a6000"   resource type: instance   time unit: hour
  Filter:  gpu_model  eq  nvidia-a6000
  Price:   gpu_count  →  0.47 $/h per device
```

The GPU rule adds on top of your per-vCPU / per-GB rules, so a GPU flavor's total is
`CPU/RAM components + gpu_count × model rate`. Non-GPU flavors carry `gpu_count = 0` and
are unaffected. A ready-made competitor-benchmarked rate card (RunPod/Lambda for GPU,
DigitalOcean/OVH/AWS for the rest) ships in the repo: `docs/pricing-rate-card.md` +
`deploy/seed/price-plan-seed.json`.

**Guard:** a resource that matches no enabled rule bills **zero, silently**. The cloud
provider's **GPU tab** lists *unpriced flavors* — live flavors, and classes of rented physical servers,
matching no enabled public rule — check it after adding flavors or editing rules.

## Price adjustment rules

On top of per-resource pricing, a plan can hold adjustment rules: tiered surcharges or discounts applied to the already-rated amount. Every tier pairs a starting amount with a modifier (`add` or `subtract`, expressed as a percentage or an absolute value), which lets you model things like volume discounts that deepen as spend climbs. The **Usage** action on an adjustment rule reports how much it has actually added or taken off.
