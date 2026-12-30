import assert from 'node:assert/strict'
import test from 'node:test'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { runnerImport } from 'vite'

const opts = { resolve: { alias: { '@': new URL('../src', import.meta.url).pathname } } }
const {module: {vaultClient, overview, parseFields, validPath, cipherOK, plaintextOK}} = await runnerImport('./src/pages/vault/client.ts', opts)
const {module: {vaultBindings}} = await runnerImport('./src/pages/vault/bindings.ts', opts)
const {module: {SecretPanel, TransitPanel}} = await runnerImport('./src/pages/vault/panels.tsx', opts)
const target = {pid: 'test-project', location: 'test-location', serviceId: 'test-vault'}
const info = {state:'ready', ...target, canRead:true, canWrite:true, canAdmin:true, secretCount:1, keyCount:2, keyLimit:4, secretLimit:6}
const key = {name:'unit-key', latestVersion:3, minDecryptionVersion:1}
const fields = {example:'synthetic-test-value'}
const token = 'synthetic-test-session'
const base = 'https://example.invalid/api/v1'
const client = (signal = new AbortController().signal) => vaultClient(base, target, token, signal)

test('binding needs both attached service IDs and an explicit relationship; never substitutes a region', () => {
  const compute = {provider:'proxmox', id:target.location}
  const vault = {provider:'vault', id:target.serviceId, location:target.location}
  assert.deepEqual(vaultBindings([vault,compute]), [{id:vault.id, location:compute.id, label:`${compute.id} · ${vault.id}`}])
  for (const rows of [[vault], [compute], [compute,{...vault,location:undefined}], [compute,{...vault,location:'region'}], [compute,{...vault,status:'DISABLED'}]]) assert.deepEqual(vaultBindings(rows), [])
})

test('complete, bound readiness proof required; unknown fields not retained', () => {
  for (const bad of [{location:'other'}, {serviceId:'other'}, {state:'applied'}, {canRead:'true'}, {keyLimit:-1}, {secretCount:null}, {canAdmin:undefined}]) {
    assert.throws(() => overview({...info,...bad}, target))
  }
  assert.deepEqual(overview({...info, surprise:fields},target),info)
  assert.equal(overview({...info,state:'disabled'},target).state,'disabled')
})

test('checked path, fields, binary base64 and opaque printable ciphertext', () => {
  assert.equal(validPath('shop/db'),true)
  for (const bad of ['../ab', '/ab','abc/','ab//cd','abc?','abc\n','é',Array(9).fill('a').join('/'),'x'.repeat(65)]) assert.equal(validPath(bad),false)
  assert.deepEqual(parseFields(JSON.stringify(fields)),fields)
  for (const bad of ['{}','null','[]','{"x":false}','{"a/b":"x"}','{"x":"'+ 'é'.repeat(17000)+'"}', '{'+fields.example]) assert.throws(() => parseFields(bad), e => !e.message.includes(fields.example))
  assert.equal(plaintextOK('AP8='),true)
  for (const bad of ['', 'AP8','AP8=\n', 'AB==', btoa('x'.repeat(32769))]) assert.equal(plaintextOK(bad),false)
  assert.equal(cipherOK('vault:v1:abc='),true)
  assert.equal(cipherOK('label with spaces'),false)
})

test('every request is scoped and no-store, no cross-location retry, values only in explicit bodies', async t => {
  const path = 'shop/db', version = 2, cas = 3, ciphertext = 'vault:v1:TEST', plaintext = 'AP8='
  const c = client()
  const history = {currentVersion:cas, versions:[{version,deleted:false,destroyed:false}]}
  const cases = [
    [() => c.info(), '', 'GET', undefined, info],
    [() => c.paths(), '/secrets', 'GET', undefined, {paths:[path]}],
    [() => c.history(path), '/versions', 'GET', undefined, history],
    [() => c.save(path,cas,JSON.stringify(fields)), '/secrets','PUT',{path,cas,fields},{version:cas+1}],
    [() => c.reveal(path,version), '/reveal','POST',{path,version},{version,fields}],
    [() => c.versionAction('restore',path,version,cas),'/versions/restore','POST',{path,version,cas},{version:cas+1}],
    ...['delete','undelete'].map(a => [() => c.versionAction(a,path,version,cas),`/versions/${a}`,'POST',{path,version},{version}]),
    [() => c.keys(),'/keys','GET',undefined,{keys:[key]}],
    [() => c.createKey(key.name),'/keys','POST',{name:key.name},key],
    [() => c.rotate(key),`/keys/${key.name}/rotate`,'POST',{expectedVersion:key.latestVersion},{...key,latestVersion:4}],
    [() => c.transit('encrypt',key.name,plaintext),`/keys/${key.name}/encrypt`,'POST',{plaintext},{ciphertext}],
    [() => c.transit('decrypt',key.name,ciphertext),`/keys/${key.name}/decrypt`,'POST',{ciphertext},{plaintext}],
  ]
  for (const [call,suffix,method,body,data] of cases) {
    const mock = t.mock.method(globalThis,'fetch',async (url,o) => {
      const parsed = new URL(url)
      assert.equal(parsed.origin,'https://example.invalid'); assert.equal(parsed.pathname,`/api/v1/project/${target.pid}/vault${suffix}`)
      assert.deepEqual(Object.fromEntries(parsed.searchParams), {serviceId:target.serviceId,location:target.location,...(suffix === '/versions' ? {path} : {})})
      assert.equal(o.cache,'no-store'); assert.equal(o.redirect,'error'); assert.equal(o.credentials,'omit'); assert.equal(o.referrerPolicy,'no-referrer')
      assert.equal(o.headers.Authorization, `Bearer ${token}`); assert.equal(o.headers['x-service-id'],undefined)
      assert.equal(o.method,method); assert.deepEqual(o.body === undefined ? undefined : JSON.parse(o.body),body)
      return Response.json({data})
    })
    await call(); assert.equal(mock.mock.callCount(),1); mock.mock.restore()
  }
})

test('conflicts and backend/parser errors never echo body, retry or fabricate data', async t => {
  const responses = [Response.json({errors:{message:fields.example}},{status:409}),new Response(fields.example),Response.json(info),Response.json({errors:{message:fields.example},data:info})]
  const mock = t.mock.method(globalThis,'fetch',async () => responses.shift())
  await assert.rejects(client().save('a',0,JSON.stringify(fields)), e => e.status === 409 && !e.message.includes(fields.example))
  for (let n=0;n<3;n++) await assert.rejects(client().info(), e => !e.message.includes(fields.example))
  await assert.rejects(client().transit('encrypt','../leak','AP8=')); await assert.rejects(client().versionAction('restore','a',3,3))
  assert.equal(mock.mock.callCount(),4)
})

test('a reveal already in flight cannot return a value after the pane aborts', async t => {
  const controller = new AbortController()
  let reply
  t.mock.method(globalThis,'fetch',() => new Promise(resolve => { reply = resolve }))
  const pending = client(controller.signal).reveal('shop/db',1)
  controller.abort(); reply(Response.json({data:{version:1,fields}}))
  await assert.rejects(pending, e => !e.message.includes(fields.example))
})

test('initial panels never reveal values or render write/admin actions from read permission', () => {
  const render = (Panel, rights) => renderToStaticMarkup(createElement(Panel,{info:{...info,...rights},makeClient:() => {throw Error('unexpected call')},lock:() => {}}))
  const readOnly = {canRead:true,canWrite:false,canAdmin:false}
  assert.match(render(SecretPanel,readOnly), /List paths/)
  assert.doesNotMatch(render(SecretPanel,readOnly), /Create secret|Reveal version|textarea|synthetic-test-value/)
  assert.doesNotMatch(render(TransitPanel,readOnly), /Create non-exportable key|Encrypt input|Decrypt ciphertext/)
  assert.doesNotMatch(render(SecretPanel,{canRead:false,canWrite:true}), /List paths/)
  assert.match(render(SecretPanel,{canRead:false,canWrite:true}), /Create secret/)
})
