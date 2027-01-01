import assert from 'node:assert/strict'
import test from 'node:test'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { runnerImport } from 'vite'

const opts = { resolve: { alias: { '@': new URL('../src', import.meta.url).pathname } } }
const {module: {noNewData, rotatedLately, vaultClient, overview, parseFields, validPath, cipherOK, plaintextOK}} = await runnerImport('./src/pages/vault/client.ts', opts)
const {module: {vaultBindings}} = await runnerImport('./src/pages/vault/bindings.ts', opts)
const {module: {SecretPanel, TransitPanel}} = await runnerImport('./src/pages/vault/panels.tsx', opts)
const {module: {EnablePanel}} = await runnerImport('./src/pages/vault/EnablePanel.tsx', opts)
const {module: {RemovePanel}} = await runnerImport('./src/pages/vault/RemovePanel.tsx', opts)
const {module: {OverviewFacts}} = await runnerImport('./src/pages/vault/OverviewFacts.tsx', opts)
const {module: {OnceOnlyToken}} = await runnerImport('./src/pages/vault/ConnectPanel.tsx', opts)
const {module: {ReviewPanel, Quarantine}} = await runnerImport('./src/pages/vault/ReviewPanel.tsx', opts)
const {module: {MemoryRouter}} = await runnerImport('react-router-dom', opts)
const {module: {enableAttempt}} = await runnerImport('./src/pages/vault/enableAttempt.ts', opts)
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
  const itemId = '0123456789abcdef01234567'
  const history = {currentVersion:cas, itemId, versions:[{version,deleted:false,destroyed:false}]}
  const cases = [
    [() => c.info(), '', 'GET', undefined, info],
    [() => c.paths(), '/secrets', 'GET', undefined, {paths:[path]}],
    [() => c.history(path), '/versions', 'GET', undefined, history],
    [() => c.save(path,cas,JSON.stringify(fields)), '/secrets','PUT',{path,cas,fields},{version:cas+1}],
    [() => c.reveal(path,version), '/reveal','POST',{path,version},{version,fields}],
    [() => c.versionAction('restore',path,version,cas),'/versions/restore','POST',{path,version,cas},{version:cas+1}],
    ...['delete','undelete'].map(a => [() => c.versionAction(a,path,version,cas),`/versions/${a}`,'POST',{path,version},{version}]),
    [() => c.destroy(path,itemId,version,`${path} ${version}`),'/destroy','POST',{path,itemId,version,confirmation:`${path} ${version}`},{version}],
    [() => c.forget(path,itemId,path),'/forget','POST',{path,itemId,confirmation:path},{forgotten:true}],
    [() => c.keys(),'/keys','GET',undefined,{keys:[key]}],
    [() => c.release(info,'path',path),'/quarantine/release','POST',{path,confirmation:path},{version}],
    [() => c.release(info,'key',key.name),'/quarantine/release','POST',{key:key.name,confirmation:key.name},{version}],
    [() => c.createKey(key.name),'/keys','POST',{name:key.name},key],
    [() => c.rotate(key),`/keys/${key.name}/rotate`,'POST',{expectedVersion:key.latestVersion},{...key,latestVersion:4}],
    [() => c.configureKey(info,key,2),`/keys/${key.name}/config`,'POST',{expectedVersion:key.latestVersion,minDecryptionVersion:2},{...key,minDecryptionVersion:2}],
    [() => c.deleteKey(info,key,key.name),`/keys/${key.name}/delete`,'POST',{expectedVersion:key.latestVersion,confirm:key.name},{name:key.name,deleted:true}],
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

test('key management needs this location, admin access, a valid floor and exact deletion confirmation', async t => {
  const c = client()
  const mock = t.mock.method(globalThis,'fetch',async () => Response.json({data:key}))
  for (const denied of [{...info,canAdmin:false},{...info,location:'other'}]) {
    await assert.rejects(c.configureKey(denied,key,2), e => e.status === 403)
    await assert.rejects(c.deleteKey(denied,key,key.name), e => e.status === 403)
  }
  for (const floor of [0,1.5,4]) await assert.rejects(c.configureKey(info,key,floor))
  await assert.rejects(c.deleteKey(info,key,'other'))
  for (const name of ['-orders','orders-','orders.','.orders','','a'.repeat(65)]) await assert.rejects(c.createKey(name))
  assert.equal(mock.mock.callCount(),0)
  await assert.rejects(c.configureKey(info,key,2)) // unchanged floor
  await assert.rejects(c.deleteKey(info,key,key.name)) // still present
  assert.equal(mock.mock.callCount(),2)
})

test('conflicts and backend/parser errors never echo body, retry or fabricate data', async t => {
  const responses = [Response.json({errors:{message:fields.example}},{status:409}),new Response(fields.example),Response.json(info),Response.json({errors:{message:fields.example},data:info})]
  const mock = t.mock.method(globalThis,'fetch',async () => responses.shift())
  await assert.rejects(client().save('a',0,JSON.stringify(fields)), e => e.status === 409 && !e.message.includes(fields.example))
  for (let n=0;n<3;n++) await assert.rejects(client().info(), e => !e.message.includes(fields.example))
  await assert.rejects(client().transit('encrypt','../leak','AP8=')); await assert.rejects(client().versionAction('restore','a',3,3))
  await assert.rejects(client().destroy('shop/db','0123456789abcdef01234567',2,'shop/db 1'))
  await assert.rejects(client().forget('shop/db','0123456789abcdef01234567','shop/other'))
  await assert.rejects(client().forget('shop/db','','shop/db'))
  assert.equal(mock.mock.callCount(),4)
})

test('only the exact answers about new data and a recent rotation are recognised', async t => {
  const responses = [Response.json({errors:{code:503,message:noNewData}},{status:503}),Response.json({errors:{message:`${noNewData} ${fields.example}`}},{status:503}),new Response(fields.example,{status:503}),Response.json({errors:{message:noNewData}},{status:409}),
    Response.json({errors:{code:409,message:rotatedLately}},{status:409}),Response.json({errors:{message:`${rotatedLately} ${fields.example}`}},{status:409}),Response.json({errors:{message:rotatedLately}},{status:503})]
  t.mock.method(globalThis,'fetch',async () => responses.shift())
  for (const [status, answer] of [[503,noNewData],[503,''],[503,''],[409,''],[409,rotatedLately],[409,''],[503,'']])
    await assert.rejects(client().save('a',0,JSON.stringify(fields)), e => e.status === status && e.answer === answer && !e.message.includes(fields.example))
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

const eligible = { ...info, state:'disabled', canEnable:true, canAdmin:false, canRead:false, canWrite:false, secretCount:0, keyCount:0 }
test('onboarding requires an explicit joint authorization decision; neither attachment nor canAdmin suffices', () => {
  const render = (decision,tgt=target) => renderToStaticMarkup(createElement(EnablePanel,{
    info:overview(decision,target), target:tgt, makeClient:() => {throw Error('no automatic enable')}, refresh:()=>{}, lock:()=>{}, onReady:()=>{},
  }))
  assert.match(render(eligible), /Enable for project/)
  assert.doesNotMatch(render(eligible), /Confirm enable|List paths|List keys/)
  for (const canEnable of [undefined,false,0,1,'true',{}]) assert.doesNotMatch(render({...eligible,canEnable,canAdmin:true}), /Enable for project/)
  for (const field of ['pid','serviceId','location']) assert.doesNotMatch(render(eligible,{...target,[field]:'other'}), /Enable for project/)
  assert.doesNotMatch(render({...eligible,state:'ready'}), /Enable for project/)
  assert.match(render({...eligible,state:'pending'}), /setup is pending.*Resume setup/)
  assert.doesNotMatch(render({...eligible,state:'pending',canEnable:false}), /Resume setup/)
})

test('one explicit confirmation rechecks only the selected scope, then POSTs exactly {} once', async t => {
  const methods = []
  t.mock.method(globalThis,'fetch',async (url,req) => {
    const {pathname,searchParams} = new URL(url)
    assert.deepEqual(Object.fromEntries(searchParams),{serviceId:target.serviceId,location:target.location})
    assert.equal(req.cache,'no-store'); assert.equal(req.redirect,'error'); assert.equal(req.credentials,'omit')
    methods.push(req.method)
    if (req.method === 'GET') {
      assert.equal(pathname,`/api/v1/project/${target.pid}/vault`); assert.equal(req.body,undefined)
      return Response.json({data:{...eligible,state:'pending'}})
    }
    assert.equal(pathname,`/api/v1/project/${target.pid}/vault/enable`); assert.equal(req.headers['Content-Type'],'application/json'); assert.equal(req.body,'{}')
    return Response.json({data:info})
  })
  const a = enableAttempt(eligible,target,client); const results = []
  const submit = () => a.submit(v => results.push(v), assert.fail)
  assert.deepEqual(methods,[])
  await Promise.all([submit(),submit()]); await submit()
  assert.deepEqual(results,[info]); assert.deepEqual(methods,['GET','POST'])
})

test('a missing, withdrawn, conflicting or mismatched proof never sends an enable POST', async t => {
  const mock = t.mock.method(globalThis,'fetch')
  for (const field of ['pid','location','serviceId']) await assert.rejects(client().enable({...eligible,[field]:'other'}))
  await assert.rejects(client().enable({...eligible,canEnable:false})); assert.equal(mock.mock.callCount(),0)
  for (const fresh of [info,{...eligible,canEnable:false},{...eligible,location:'other'},null]) {
    mock.mock.mockImplementation(async (_url,o) => {assert.equal(o.method,'GET'); return Response.json({data:fresh})})
    const before = mock.mock.callCount(); await assert.rejects(client().enable(eligible)); assert.equal(mock.mock.callCount(),before+1)
  }
})

test('uncertain enable consumes the attempt; pending, malformed, mismatched and rejected results never open data', async t => {
  for (const response of [Response.json({data:eligible}),Response.json({data:{...info,location:'other'}}),Response.json({data:info},{status:202}),
    Response.json({error:fields},{status:409}),new Response(fields.example,{status:503})]) {
    const mock = t.mock.method(globalThis,'fetch',async (_u,o) => o.method === 'GET' ? Response.json({data:eligible}) : response)
    const errors = []; const a = enableAttempt(eligible,target,client)
    await a.submit(assert.fail, m => errors.push(m)); await a.submit(assert.fail, assert.fail)
    assert.equal(errors.length,1); assert.match(errors[0],/Check status/); assert.doesNotMatch(errors[0],/synthetic-test-value/)
    assert.equal(mock.mock.callCount(),2); mock.mock.restore()
  }
})

test('leaving the target while confirming cancels preflight and suppresses late enable success', async t => {
  for (const pause of ['GET','POST']) {
    let release, started
    const pending = new Promise(resolve => {started = resolve})
    const mock = t.mock.method(globalThis,'fetch',async (_u,o) => {
      if (o.method === pause) {started(); return new Promise(resolve => {release = resolve})}
      return Response.json({data:eligible})
    })
    const a = enableAttempt(eligible,target,client)
    const p = a.submit(assert.fail,assert.fail); await pending; a.cancel()
    release(Response.json({data:pause === 'GET' ? eligible : info})); await p
    assert.equal(mock.mock.callCount(),pause === 'GET' ? 1 : 2); mock.mock.restore()
  }
})

test('removal is offered by the project API alone, names the loss and sends the confirmed counts once', async t => {
  const removable = {...info, canRemove:true}
  const render = v => renderToStaticMarkup(createElement(RemovePanel,{info:overview(v,target),makeClient:() => {throw Error('unexpected call')},lock:() => {},refresh:() => {},onDetached:() => {}}))
  assert.match(render(removable), /1 secret paths.*2 Transit keys.*cannot be cancelled/)
  assert.doesNotMatch(render(removable), /Confirm removal/)
  for (const canRemove of [undefined,false,'true',1]) assert.doesNotMatch(render({...info,canRemove}), /Remove Vault…/)
  assert.match(render({...removable,state:'disabled'}), /Detach Vault…/)
  for (const state of ['pending','unavailable','review']) { // a namespace exists or may exist
    assert.match(render({...removable,state}), /Remove Vault…/); assert.doesNotMatch(render({...removable,state}), /Detach/)
  }
  assert.equal(overview({...removable,state:'removing',canEnable:true},target).canRemove, undefined)
  assert.equal(overview({...removable,state:'removing',canEnable:true},target).canEnable, undefined)

  const sent = []
  let state = 'removing'
  t.mock.method(globalThis,'fetch',async (url,o) => {
    assert.equal(new URL(url).pathname,`/api/v1/project/${target.pid}/vault/remove`); assert.equal(o.method,'POST')
    sent.push(JSON.parse(o.body))
    return Response.json({data:{serviceId:target.serviceId,location:target.location,state}})
  })
  await client().remove(removable,'shop')
  await assert.rejects(client().remove({...removable,state:'disabled'},'shop')) // removing is not detached
  state = 'detached'
  await client().remove({...removable,state:'disabled'},'shop')
  await assert.rejects(client().remove(removable,'')); await assert.rejects(client().remove(info,'shop'), e => e.status === 403)
  await assert.rejects(client().remove({...removable,location:'other'},'shop'), e => e.status === 403)
  assert.deepEqual(sent,[{confirm:'shop',secretCount:1,keyCount:2},{confirm:'shop'},{confirm:'shop'}])
})

const namespace = `p-${'1'.repeat(24)}-${'2'.repeat(24)}`
const connection = {address:'https://vault.example.test', namespace, region:'az1', kvMount:'secret', transitMount:'transit'}
const details = {price:{secretHour:'0.000547945',keyHour:'0.001369863',currency:'EUR'}, measuredAt:'2026-01-02T03:04:05Z', measuredStale:true, backupAt:'2026-01-02T01:04:05Z', backupStale:true, voters:1, nextLoginExpiry:'2030-01-02T03:04:05Z'}

test('overview details are optional, checked and stripped of anything unknown', () => {
  const here = {...target, pid:'1'.repeat(24)}, base = {...info, ...here}
  assert.deepEqual(overview({...base, ...details, price:{...details.price,rule:'x'}, connection:{...connection,token}}, here), {...base, ...details, connection})
  assert.deepEqual(overview(base, here), base)
  for (const bad of [{price:{secretHour:'-1',keyHour:'0'}}, {price:{secretHour:0,keyHour:'0'}}, {price:{...details.price,currency:'euro'}}, {backupAt:'yesterday'}, {voters:0}, {nextLoginExpiry:1},
    ...[{address:'http://vault.example.test'},{address:'https://user@vault.example.test'},{address:'https://vault.example.test/path'},{namespace:`p-${'3'.repeat(24)}-${'2'.repeat(24)}`},{region:undefined}].map(c => ({connection:{...connection,...c}}))])
    assert.throws(() => overview({...base, ...bad}, here), JSON.stringify(bad))
})

test('missing, zero and custom prices, late numbers and a single server stay distinct', () => {
  const render = o => renderToStaticMarkup(createElement(OverviewFacts, {info:{...info, ...o}}))
  assert.match(render(details), /€0\.40 per secret path and €1\.00 per Transit key.*Usage measured.*Late.*Last backup.*The next backup is late.*Next login expiry.*2030-01-02T03:04:05Z.*One server/)
  assert.match(render({voters:3, price:{secretHour:'0',keyHour:'0'}}), /\$0\.00 per secret path/)
  const plain = render({voters:3})
  assert.match(plain, /No price applies here.*Not yet.*None yet/)
  assert.doesNotMatch(plain, /One server|Late|late|Next login expiry/)
  assert.match(render({state:'disabled', voters:1}), /6 secret paths and 4 Transit keys/)
  assert.equal(render({state:'unavailable'}), '') // switched off: nothing is known, so no price is denied
})

test('a CLI token needs the connection of this location, is asked for once and shown without a copy action', async t => {
  const here = {...target, pid:'1'.repeat(24)}, ready = {...info, ...here, connection}
  const c = vaultClient(base, here, token, new AbortController().signal)
  let calls = 0, answer
  const issued = {token:'synthetic-cli-token', namespace, expiresAt:'2030-01-02T03:04:05Z', write:false, sessionId:'4'.repeat(24)}
  t.mock.method(globalThis, 'fetch', async (url, o) => {
    calls++
    assert.equal(new URL(url).pathname, `/api/v1/project/${here.pid}/vault/token`)
    assert.ok(!url.includes(issued.token)); assert.equal(o.method, 'POST'); assert.equal(o.cache, 'no-store')
    return Response.json({data: answer(JSON.parse(o.body))})
  })
  for (const [i, write] of [[{...ready,connection:undefined},false],[{...ready,state:'pending'},false],[{...ready,location:'other'},false],[{...ready,canWrite:false},true]])
    await assert.rejects(c.cliToken(i, write), {status:403})
  assert.equal(calls, 0)
  answer = body => { assert.deepEqual(body, {}); return issued }
  assert.deepEqual(await c.cliToken(ready, false), {token:issued.token, expiresAt:issued.expiresAt, write:false})
  answer = body => { assert.deepEqual(body, {write:true}); return {...issued, write:true} }
  assert.equal((await c.cliToken(ready, true)).write, true)
  for (const bad of [{namespace:'other'},{write:true},{token:''},{token:'a b'},{expiresAt:'soon'}]) {
    answer = () => ({...issued, ...bad})
    await assert.rejects(c.cliToken(ready, false), e => !String(e.stack).includes(issued.token))
  }
  assert.equal(calls, 7)
  const markup = renderToStaticMarkup(createElement(OnceOnlyToken, {issued, dismiss:assert.fail}))
  assert.match(markup, /data-private="true".*synthetic-cli-token.*can only read.*Hide token now/)
  assert.doesNotMatch(markup, /Copy|Download|href/)
})

const changed = {usable:true, lostSecrets:['shop/lost'], changedSecrets:[{name:'shop/db',recorded:3,restored:2}], unknownSecrets:['shop/old'], lostKeys:[], changedKeys:[], unknownKeys:['stray'],
  members:[{id:'m1',name:'ann@example.invalid',canRead:true,canWrite:false,canAdmin:true}], endedLogins:['orders'], digest:'a'.repeat(64)}
const reviewed = {...info, state:'review', canRead:false, canWrite:false, canAdmin:false, canReview:true}

test('a review is offered only in its state and by the project API; one page has the lists, the people and one confirmation', () => {
  for (const state of ['ready','disabled','pending','unavailable','removing']) assert.equal(overview({...reviewed,state},target).canReview, undefined)
  for (const canReview of [undefined,false,'true']) assert.equal(overview({...reviewed,canReview},target).canReview, undefined)
  assert.equal(overview(reviewed,target).canReview, true)
  const render = (v, initial) => renderToStaticMarkup(createElement(MemoryRouter,null,createElement(ReviewPanel,{info:overview(v,target),initial,makeClient:() => {throw Error('unexpected call')},lock:() => {},refresh:() => {}})))
  const page = render(reviewed,changed)
  for (const text of [/shop\/lost/,/shop\/db: version 2, was 3/,/shop\/old/,/stray \(Transit key\)/,/ann@example.invalid: read, administer/,/orders/,/Type the project name/]) assert.match(page,text)
  assert.equal(page.match(/<form/g).length,1)
  assert.doesNotMatch(render(reviewed,{...changed,usable:false}), /Open Vault</)
  assert.match(render(reviewed,{...changed,usable:false}), /Remove this Vault below/)
  const other = render({...reviewed,canReview:false})
  assert.match(other,/A Vault administrator of this project must review it.*this location is switched off at the moment/); assert.doesNotMatch(other,/<form/)
  const held = canAdmin => renderToStaticMarkup(createElement(Quarantine,{names:['shop/old'],canAdmin,release:assert.fail}))
  assert.match(held(true),/shop\/old.*Release…/); assert.doesNotMatch(held(false),/Release…/)
  assert.equal(renderToStaticMarkup(createElement(Quarantine,{names:[],canAdmin:true,release:assert.fail})),'')
})

test('a review confirms the digest of the lists that were shown, once', async t => {
  const sent = []
  let data = {...changed, surprise:fields}
  t.mock.method(globalThis,'fetch',async (url,o) => {
    assert.equal(new URL(url).pathname,`/api/v1/project/${target.pid}/vault/review`)
    sent.push([o.method,o.body && JSON.parse(o.body)])
    return Response.json({data: o.method === 'POST' ? {state:'ready'} : data})
  })
  assert.deepEqual(await client().review(reviewed),changed)
  await client().confirmReview(reviewed,changed,'shop')
  assert.deepEqual(sent,[['GET',undefined],['POST',{confirm:'shop',digest:changed.digest}]])
  await assert.rejects(client().confirmReview(reviewed,changed,'')); await assert.rejects(client().confirmReview(reviewed,{...changed,usable:false},'shop'))
  for (const proof of [info,{...reviewed,canReview:undefined},{...reviewed,location:'other'}]) {
    await assert.rejects(client().review(proof), e => e.status === 403); await assert.rejects(client().confirmReview(proof,changed,'shop'), e => e.status === 403)
  }
  assert.equal(sent.length,2)
  for (const bad of [{digest:'x'},{members:[{id:'m1'}]},{unknownSecrets:['../a']},{changedKeys:[{name:'k',recorded:1}]},{usable:'true'}]) {
    data = {...changed,...bad}; await assert.rejects(client().review(reviewed))
  }
})
