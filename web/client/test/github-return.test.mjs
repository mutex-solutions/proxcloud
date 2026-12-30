import assert from 'node:assert/strict'
import test from 'node:test'

// No OIDC service, browser storage or network needed to prove the pre-mount boundary.
test('only the GitHub callback is stripped and its values can be taken once', async () => {
  let replacements = []
  globalThis.window = { location: { pathname: '/', search: '?code=oidc&state=oidc-state' }, history: { replaceState: (...args) => replacements.push(args) } }
  const normal = await import('../src/lib/github-return.ts?oidc')
  assert.equal(normal.takeGitHubReturn(), undefined)
  assert.deepEqual(replacements, [])
  window.location = { pathname: '/github/callback', search: '?code=fixture&state=fixture-state&installation_id=123' }
  const callback = await import('../src/lib/github-return.ts?github')
  assert.deepEqual(replacements, [[null, '', '/github/callback']])
  assert.deepEqual(callback.takeGitHubReturn(), { code: 'fixture', state: 'fixture-state', approval: false, denied: false })
  assert.equal(callback.takeGitHubReturn(), undefined)
  delete globalThis.window
})
