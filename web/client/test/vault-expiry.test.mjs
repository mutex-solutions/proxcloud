import assert from 'node:assert/strict'
import test from 'node:test'
// Some Node distributions omit built-in TypeScript support. In that case
// use the same local Vite loader as the rest of the Vault client tests.
const {appExpiryWarning, vaultClient} = await import('../src/pages/vault/client.ts').catch(async error => {
  if (!['ERR_NO_TYPESCRIPT', 'ERR_UNKNOWN_FILE_EXTENSION'].includes(error.code)) throw error
  const {runnerImport} = await import('vite')
  return (await runnerImport('./src/pages/vault/client.ts')).module
})

test('expiry notices follow only the newest verified list, never a credential or raw provider string', async t => {
  const target = {pid: 'project', serviceId: 'store', location: 'site'}
  const info = {...target, state: 'ready', canAdmin: true}
  const client = vaultClient('https://fixture.invalid/api/v1', target, 'fixture', new AbortController().signal)
  const login = {id: 'a'.repeat(24), name: 'orders', path: 'private/leaf', state: 'active', expiresAt: '2030-01-02T12:00:00Z'}
  let row
  const request = t.mock.method(globalThis, 'fetch', async (_url, options) => {
    assert.equal(options.method, 'GET')
    assert.equal(options.cache, 'no-store')
    return Response.json({data: {logins: row ? [row] : []}})
  })
  await assert.rejects(client.apps({...info, canAdmin: false}))
  await assert.rejects(client.apps({...info, location: 'other'}))
  assert.equal(request.mock.callCount(), 0)
  for (const [field, expected] of [[14, /14 days/], [1, /24 hours/], [1, /24 hours/]]) {
    row = {...login, expiryWarningDays: field, message: 'private-field'}
    const result = await client.apps(info)
    assert.equal(result.logins.length, 1)
    const text = appExpiryWarning(result.logins[0])
    assert.match(text, expected)
    assert.doesNotMatch(text, /private|orders|2030/)
  }
  for (const change of [{state: 'blocked'}, {state: 'pending'}, {state: 'expired'}, {expiresAt: undefined},
    {expiryWarningDays: undefined}, {expiryWarningDays: '1'}, {expiryWarningDays: 'private-field'}, {expiryWarningDays: 7}]) {
    row = {...login, expiryWarningDays: 1, ...change}
    const latest = (await client.apps(info)).logins[0]
    assert.equal(latest.expiryWarningDays, undefined)
    assert.equal(appExpiryWarning(latest), undefined)
  }
  row = undefined
  assert.deepEqual((await client.apps(info)).logins, [])
})
