import assert from 'node:assert/strict'
import test from 'node:test'
import { runnerImport } from 'vite'

// No OIDC service, browser storage or network needed to prove the pre-mount boundary.
test('only the GitHub callback is stripped and its values can be taken once', async t => {
  const replacements = []
  t.after(() => { delete globalThis.window })
  globalThis.window = { location: { pathname: '/', search: '?code=oidc&state=oidc-state' }, history: { replaceState: (...args) => replacements.push(args) } }
  const { module: normal } = await runnerImport('./src/lib/github-return.ts')
  assert.equal(normal.gitHubReturnStatus(), 'missing')
  assert.equal(normal.takeGitHubReturn(), undefined)
  assert.deepEqual(replacements, [])
  window.location = { pathname: '/github/callback', search: '?code=fixture&state=fixture-state&installation_id=123' }
  const { module: callback } = await runnerImport('./src/lib/github-return.ts')
  assert.deepEqual(replacements, [[null, '', '/github/callback']])
  assert.equal(callback.gitHubReturnStatus(), 'ready')
  assert.equal(callback.gitHubReturnStatus(), 'ready')
  assert.deepEqual(callback.takeGitHubReturn(), { code: 'fixture', state: 'fixture-state', approval: false, denied: false })
  assert.equal(callback.gitHubReturnStatus(), 'missing')
  assert.equal(callback.takeGitHubReturn(), undefined)
})

test('approval, denial and incomplete responses do not prompt an exchange', async t => {
  t.after(() => { delete globalThis.window })
  for (const [search, expected] of [
    ['?setup_action=request', 'approval'], ['?setup_action=request&error=denied', 'missing'],
    ['?code=fixture&state=fixture-state&error=denied', 'missing'], ['?code=fixture', 'missing'],
    ['?state=fixture-state', 'missing'], ['', 'missing'],
  ]) {
    const replacements = []
    globalThis.window = { location: { pathname: '/github/callback', search }, history: { replaceState: (...args) => replacements.push(args) } }
    const { module: callback } = await runnerImport('./src/lib/github-return.ts')
    assert.equal(callback.gitHubReturnStatus(), expected)
    assert.deepEqual(replacements, [[null, '', '/github/callback']])
    assert.ok(callback.takeGitHubReturn())
    assert.equal(callback.gitHubReturnStatus(), 'missing')
    assert.equal(callback.takeGitHubReturn(), undefined)
  }
})
