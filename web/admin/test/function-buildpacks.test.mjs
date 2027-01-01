import assert from 'node:assert/strict'
import test from 'node:test'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { AuthContext } from 'react-oidc-context'
import { runnerImport } from 'vite'

const config = { resolve: { alias: { '@': new URL('../src', import.meta.url).pathname } } }
globalThis.window = { location: { search: '' } }
const { module: { emptyForm, formToSpec, specToForm } } = await runnerImport('./src/pages/platform/model.ts', config)
const { module: { GitHubBuildSettings } } = await runnerImport('./src/pages/platform/InstallSteps.tsx', config)

const builds = { enabled: true, acknowledgeSharedNode: true, mirrors: null, buildpacks: false }
const form = { ...emptyForm, registry: { ...emptyForm.registry, enabled: true }, sandbox: {
  ...emptyForm.sandbox, placement: 'shared', functions: { ...emptyForm.sandbox.functions, enabled: true, builds },
} }
const savedBuilds = f => formToSpec(f).sandbox?.functions?.builds

test('Buildpacks setting is default-off, round-trips and is suppressed without its parents', () => {
  const spec = formToSpec(form)
  assert.equal(Object.hasOwn(savedBuilds(form), 'buildpacks'), false)
  assert.equal(specToForm('fixture', spec).sandbox.functions.builds.buildpacks, false)
  spec.sandbox.functions.builds.buildpacks = true
  const on = specToForm('fixture', spec)
  assert.equal(on.sandbox.functions.builds.buildpacks, true)
  assert.deepEqual(savedBuilds(on), spec.sandbox.functions.builds)
  for (const sandbox of [
    { ...on.sandbox, placement: 'off' },
    { ...on.sandbox, placement: 'separate' },
    { ...on.sandbox, functions: { ...on.sandbox.functions, enabled: false } },
    ...['enabled', 'acknowledgeSharedNode', 'buildpacks'].map(key => ({ ...on.sandbox, functions: {
      ...on.sandbox.functions, builds: { ...on.sandbox.functions.builds, [key]: false },
    } })),
  ]) {
    assert.equal(savedBuilds({ ...on, sandbox })?.buildpacks, undefined)
  }
  assert.equal(savedBuilds({ ...on, registry: { ...on.registry, enabled: false } })?.buildpacks, undefined)
})

test('Buildpacks checkbox is labelled and only editable with consent, rights and a pinned release', () => {
  const render = (props = {}) => {
    const client = new QueryClient()
    const html = renderToStaticMarkup(createElement(AuthContext.Provider, { value: { isAuthenticated: false } },
      createElement(QueryClientProvider, { client }, createElement(GitHubBuildSettings, {
        value: builds, onChange: assert.fail, canManage: true, canEnable: true, buildpacksOffered: true, ready: false, dirty: false, problems: [], ...props,
      }))))
    client.clear()
    return html
  }
  const checkbox = html => html.match(/<button\b[^>]*\bid="sbxFnBuildpacks"[^>]*>/)?.[0]
  const html = render()
  assert.match(html, /<label[^>]*for="sbxFnBuildpacks"[^>]*>Allow Buildpacks/)
  assert.match(checkbox(html), /role="checkbox".*aria-checked="false"/)
  assert.match(checkbox(html), /aria-describedby="sbxFnBuildpacks-hint"/)
  assert.doesNotMatch(checkbox(html), /\sdisabled=/)
  assert.equal(checkbox(render({ value: undefined })), undefined)
  assert.equal(checkbox(render({ canEnable: false })), undefined)
  assert.match(checkbox(render({ canManage: false })), /\sdisabled=/)
  const oldBOM = render({ buildpacksOffered: false })
  assert.match(checkbox(oldBOM), /\sdisabled=/)
  assert.match(oldBOM, /Upgrade before enabling/)
  assert.match(checkbox(render({ value: { ...builds, buildpacks: true } })), /aria-checked="true"/)
})
