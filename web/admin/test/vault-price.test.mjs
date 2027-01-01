import assert from 'node:assert/strict'
import test from 'node:test'
import { runnerImport } from 'vite'

const { module: { readVaultPrice, vaultMonthlyRates, vaultPriceRule } } = await runnerImport('./src/pages/platform/vaultPrice.ts')
const { module: { priceShown, readEffectiveBaseCurrency, readRegistryPrice, registryPriceRule, ruleText } } = await runnerImport('./src/pages/platform/registryForm.ts')

const plan = (id, extra) => ({ id, name: id, enabled: true, accessMode: 'PUBLIC', ...extra })
const plans = [plan('global'), plan('matching', {serviceProviders: [{serviceId: 'vault-one'}]}),
  plan('elsewhere', {serviceProviders: [{serviceId: 'vault-two'}]}), plan('disabled', {enabled: false}),
  plan('scoped', {accessMode: 'SCOPED'})]

test('Vault only reads enabled public plans covering the selected provider', async () => {
  const rule = vaultPriceRule('matching', '0', '1.25')
  const seen = []
  const get = async (path) => {
    seen.push(path)
    switch (path) {
      case '/admin/price-plan': return plans
      case '/admin/price-plan/global/rule': return [{resourceType: 'registry'}]
      case '/admin/price-plan/matching/rule': return [rule]
      default: assert.fail('unrelated plan read')
    }
  }
  assert.deepEqual(await readVaultPrice(get), {plan: plans[0], rules: []})
  assert.deepEqual(seen.splice(0), ['/admin/price-plan', '/admin/price-plan/global/rule'])
  const price = await readVaultPrice(get, 'vault-one')
  assert.deepEqual(price.rules, [{...rule, planName: 'matching'}])
  assert.deepEqual(vaultMonthlyRates(price.rules[0]), {secret: 0, key: 1.25})
})

test('managed service pricing uses the effective currency, not the editable default', async () => {
  for (const [effective, stored] of [['USD', 'JPY'], ['JPY', 'USD']]) {
    const rule = registryPriceRule('global', '730')
    const get = async (path) => {
      switch (path) {
        case '/admin/billing/configuration/current': return {baseCurrency: stored, effectiveBaseCurrency: effective}
        case '/admin/price-plan': return [plans[0]]
        case '/admin/price-plan/global/rule': return [rule]
        default: assert.fail(`unexpected price lookup: ${path}`)
      }
    }
    assert.equal(await readEffectiveBaseCurrency(get), effective) // also used by Vault pricing
    const price = await readRegistryPrice(get)
    assert.equal(ruleText(price.rules[0], price.currency), `1 ${effective} per GB-hour, about 730 ${effective} per GB-month`)
    assert.equal(priceShown({}, true, price), effective === 'USD' ? '0.10' : '')
  }
  assert.equal(await readEffectiveBaseCurrency(async () => ({baseCurrency: 'USD'})), '')
})

test('monthly amounts make one flat hourly rule; blanks and zero are distinct', () => {
  for (const invalid of ['', ' ', '-1', '1e2', '0.00001']) assert.equal(vaultPriceRule('global', '1', invalid), undefined)
  const rule = vaultPriceRule('global', '0.40', '1.00')
  assert.deepEqual(rule, {
    name: 'Managed Vault (per secret and key)', pricePlanId: 'global', resourceType: 'vault', timeUnit: 'hour', applyMethod: 'ADD_TO_TOTAL',
    prices: [{attributeName: 'secret_count', tiers: [{value: '0.000547945'}]}, {attributeName: 'key_count', tiers: [{value: '0.001369863'}]}],
    filters: [], modifiers: [],
  })
  const [secret, key] = rule.prices.map(({tiers}) => Number(tiers[0].value))
  assert.equal(((secret * 10 + key * 2) * 730).toFixed(2), '6.00')
  assert.equal(vaultMonthlyRates({...rule, prices: rule.prices.slice(0, 1)}), undefined)
})
