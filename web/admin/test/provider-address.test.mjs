import assert from 'node:assert/strict'
import test from 'node:test'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { runnerImport } from 'vite'

const config = { resolve: { alias: { '@': new URL('../src', import.meta.url).pathname } } }
globalThis.window = { location: { search: '' } }
const load = async file => (await runnerImport(`./src/pages/system/${file}`, config)).module
const { proxmoxFormFromService, proxmoxFormToBody, authBody } = await load('proxmoxForm.ts')
const { ProxmoxProviderForm } = await load('proxmoxProvider.tsx')
const { sandboxFormFromService, sandboxSecret } = await load('sandboxForm.ts')
const { SandboxProviderForm } = await load('sandboxProvider.tsx')

function render(component, form) {
  const client = new QueryClient()
  const html = renderToStaticMarkup(createElement(QueryClientProvider, { client },
    createElement(component, { form, mode: 'edit', setForm: assert.fail })))
  client.clear()
  return html
}

test('a new Proxmox address takes ISO and seed tokens in the save, not the connection test', () => {
  const form = proxmoxFormFromService({ config: {
    apiUrl: 'https://one.example', media: { offered: true }, metadata: { seedInventoryTokenId: 'reader@pve!inventory' },
  } })
  form.apiUrls = 'https://two.example'
  const html = render(ProxmoxProviderForm, form)
  for (const id of ['pve-media-secret', 'pve-seed-secret']) {
    assert.match(html, new RegExp(`<input[^>]*type="password"[^>]*id="${id}"|<input[^>]*id="${id}"[^>]*type="password"`))
  }
  const secret = { tokenSecret: 'platform', mediaCAPITokenSecret: 'media', seedInventoryTokenSecret: 'seed' }
  Object.assign(form, secret)
  assert.deepEqual(proxmoxFormToBody(form).secret, secret)
  assert.equal(authBody(form).mediaCAPITokenSecret, undefined)
  assert.equal(authBody(form).seedInventoryTokenSecret, undefined)
  form.apiUrls = ''
  assert.deepEqual(proxmoxFormToBody(form).secret, { tokenSecret: 'platform' })
})

test('moving the sandbox registry takes the mirror and gc passwords together', () => {
  const form = sandboxFormFromService({ config: { sandbox: { templateRegistry: 'one.example/t' } } })
  form.templateRegistry = 'two.example/t'
  assert.match(render(SandboxProviderForm, form), /Registry mirror password/)
  assert.deepEqual(sandboxSecret(form), {})
  form.registryMirror = 'mirror'
  form.registryGcPassword = 'gc'
  assert.deepEqual(sandboxSecret(form), { registryMirror: 'mirror', registryGcPassword: 'gc' })
  form.templateRegistry = 'one.example/other'
  assert.deepEqual(sandboxSecret(form), { registryGcPassword: 'gc' })
})
