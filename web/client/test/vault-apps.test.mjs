import assert from 'node:assert/strict'
import test from 'node:test'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { runnerImport } from 'vite'

globalThis.window ??= {location: {search: ''}} // the cluster picker's API client reads its settings from it
const options = {resolve:{alias:{'@':new URL('../src',import.meta.url).pathname}}}
const {module:{vaultClient, appCreateAllowed, validAppDraft}} = await runnerImport('./src/pages/vault/client.ts', options)
const {module:{AppLoginsPanel, OnceOnlyCredential}} = await runnerImport('./src/pages/vault/AppLoginsPanel.tsx', options)
// Inert fixtures generated from repeated digits; never issued by a credential service.
const target = {pid:'1'.repeat(24),serviceId:'2'.repeat(24),location:'3'.repeat(24)}
const rights = {...target,state:'ready',canAdmin:true,canRead:true}
const uuid = n => [8,4,4,4,12].map(len=>n.repeat(len)).join('-')
const credential = {id:'4'.repeat(24), namespace:`p-${target.pid}-${'5'.repeat(24)}`, roleId:uuid('6'),secretId:uuid('7'),expiresAt:'2030-01-02T01:02:03Z'}
const draft = {name:'checkout',path:'demo/data',days:90}, paths = [draft.path]
const login = {id:credential.id, path:draft.path, name:draft.name, state:'active', expiresAt:credential.expiresAt}
const empty = {...target,logins:[],canCreateApp:true}
const client = (controller=new AbortController()) => vaultClient('https://fixture.invalid/api/v1',target,'inert-test-session',controller.signal)
const answer = data => Response.json({data})

test('admin list is explicit; non-admin and disabled panels expose no list or mutation controls',()=>{
  const render = info => renderToStaticMarkup(createElement(AppLoginsPanel,{info,makeClient:assert.fail,lock:assert.fail}))
  assert.match(render({...rights,canRead:false}),/List application logins/)
  for (const overrides of [{canAdmin:false},{state:'disabled'}]) assert.doesNotMatch(render({...rights,...overrides}),/List application logins|Confirm|New application login|Revoke/)
  assert.doesNotMatch(render(rights),/Confirm|New application login|SecretID|Revoke checkout/)
})

test('creation requires an explicit current list proof, both overview rights and one selected exact path',async t=>{
  const mock = t.mock.method(globalThis,'fetch',assert.fail)
  for (const [info,list] of [[{...rights,canRead:false},empty],[{...rights,canAdmin:false},empty],[{...rights,state:'disabled'},empty],
    [rights,{...empty,pid:'other'}],[rights,{...empty,location:'other'}],[rights,{...empty,serviceId:'other'}],
    ...[undefined,false,1,'true'].map(canCreateApp=>[rights,{...empty,canCreateApp}]),[rights,{...empty,logins:Array.from({length:20},(_,i)=>({...login,name:`login-${i}`}))}]]) {
    assert.equal(appCreateAllowed(info,list),false); await assert.rejects(client().createApp(info,list,paths,draft))
  }
  for (const d of [{...draft,path:'unknown'},{...draft,path:'demo/*'},{...draft,days:0},{...draft,days:366},{...draft,days:1.5},{...draft,name:'../bad'}]) {
    assert.equal(validAppDraft(d,empty,paths),false); await assert.rejects(client().createApp(rights,empty,paths,d))
  }
  assert.equal(validAppDraft(draft,{...empty,logins:[login]},paths),false)
  assert.deepEqual(mock.mock.calls,[])
})

test('list projects metadata only and treats omitted or malformed capability as false',async t=>{
  let decision
  t.mock.method(globalThis,'fetch',async()=>answer({logins:[{...login,...{secretId:credential.secretId,roleId:credential.roleId}}],canCreateApp:decision}))
  for (decision of [undefined,false,'true',true]) {
    const list = await client().apps(rights)
    assert.deepEqual(list,{...target,logins:[login],canCreateApp:decision === true})
    assert.ok(!JSON.stringify(list).includes(credential.secretId))
  }
})

test('review displays the server-generated policy for a prefix grant', async t => {
  const wanted = {...draft,path:'demo',grant:{kind:'kv-prefix',list:true}}
  const policy = 'path "secret/metadata/demo/*" { capabilities = ["list"] }'
  const mock = t.mock.method(globalThis,'fetch',async(url,o) => {
    assert.match(new URL(url).pathname,/\/approles\/preview$/)
    assert.equal(o.method,'POST')
    assert.deepEqual(JSON.parse(o.body),wanted)
    return answer({policy})
  })
  assert.equal(await client().previewApp(rights,empty,[],wanted),policy)
  assert.equal(mock.mock.callCount(),1)
  assert.equal(validAppDraft({...wanted,grant:{kind:'kv-path',list:true}},empty,paths),false)
})

test('rechecks eligibility and sends one scoped create containing only metadata; no credential-bearing URL',async t=>{
  const methods = []
  t.mock.method(globalThis,'fetch',async(url,o)=>{
    const u = new URL(url); assert.equal(u.pathname,`/api/v1/project/${target.pid}/vault/approles`)
    assert.deepEqual(Object.fromEntries(u.searchParams),{serviceId:target.serviceId,location:target.location}); assert.equal(o.cache,'no-store'); assert.equal(o.redirect,'error')
    methods.push(o.method)
    if (o.method === 'GET') return answer({logins:[],canCreateApp:true})
    assert.deepEqual(JSON.parse(o.body),draft); return answer(credential)
  })
  assert.deepEqual(await client().createApp(rights,empty,paths,draft),credential)
  assert.deepEqual(methods,['GET','POST'])
})

test('a Kubernetes login names one account, returns no credential and is listed with its role and audience',async t=>{
  const account={clusterId:'row-1',namespace:'shop',serviceAccount:'eso'}
  const granted={...login,kubernetes:{...account,role:login.id,audience:`proxcloud-vault-${login.id}`,vaultNamespace:credential.namespace}}
  const wanted={...draft,kubernetes:account}
  for (const change of [{clusterId:''},{namespace:'../shop'},{namespace:'Shop'},{serviceAccount:''},{serviceAccount:'*'}]) assert.equal(validAppDraft({...draft,kubernetes:{...account,...change}},empty,paths),false)
  let response=granted
  const mock=t.mock.method(globalThis,'fetch',async(_u,o)=>{
    if(o.method==='GET') return answer({logins:[],canCreateApp:true})
    assert.deepEqual(JSON.parse(o.body),wanted); return answer(response)
  })
  assert.deepEqual(await client().createApp(rights,empty,paths,wanted),granted)
  const other=change=>({...granted,kubernetes:{...granted.kubernetes,...change}})
  for(const fields of [[],['db.password','db.password'],['*'],['bad/key']]) assert.equal(validAppDraft({...draft,kubernetes:{...account,fields}},empty,paths),false)
  for(const grant of [{kind:'kv-path',update:true},{kind:'kv-prefix',read:true},{kind:'transit',decrypt:true}]) {
    const scoped={...draft,path:grant.kind==='transit'?'orders':draft.path,grant}
    assert.equal(validAppDraft({...scoped,kubernetes:account},empty,paths),true)
    assert.equal(validAppDraft({...scoped,kubernetes:{...account,fields:['password']}},empty,paths),false)
  }
  assert.equal(validAppDraft({...draft,grant:{kind:'kv-path',read:true},kubernetes:{...account,fields:['password']}},empty,paths),true)
  wanted.kubernetes = {...account,fields:['username','db.password']}
  response=other({esoYaml:'kind: SecretStore\n---\nkind: ExternalSecret\n'})
  assert.deepEqual(await client().createApp(rights,empty,paths,wanted),response)
  for(response of [credential,login,{...granted,state:'blocked'},other({serviceAccount:'web'}),other({clusterId:'row-2'}),other({role:'f'.repeat(24)}),other({vaultNamespace:'root'})]) await assert.rejects(client().createApp(rights,empty,paths,wanted))
  mock.mock.mockImplementation(async()=>answer({logins:[{...granted,kubernetes:{...granted.kubernetes,accountUid:'private'}},{...login,id:'8'.repeat(24)}],canCreateApp:true}))
  assert.deepEqual((await client().apps(rights)).logins,[granted,{...login,id:'8'.repeat(24)}])
})

test('revoked proof or path/name conflict aborts issue before mutation', async t=>{
  let latest
  const mock=t.mock.method(globalThis,'fetch',async(_u,o)=>{assert.equal(o.method,'GET'); return answer(latest)})
  for (latest of [{logins:[]},{logins:[],canCreateApp:false},{logins:[login],canCreateApp:true}]) {
    await assert.rejects(client().createApp(rights,empty,paths,draft));
  }
  assert.equal(mock.mock.callCount(),3)
})

test('late issuance after leaving is suppressed, malformed and ambiguous replies are sanitized without replay',async t=>{
  let respond,finish; const started=new Promise(resolve=>{finish=resolve}); const controller=new AbortController()
  const mock=t.mock.method(globalThis,'fetch',async(_u,o)=>{
    if(o.method==='GET') return answer({logins:[],canCreateApp:true})
    finish(); return new Promise(resolve=>{respond=resolve})
  })
  const p=client(controller).createApp(rights,empty,paths,draft); await started; controller.abort(); respond(answer(credential))
  await assert.rejects(p,e=>!e.message.includes(credential.secretId)); assert.equal(mock.mock.callCount(),2)
  for(const r of [answer({...credential,namespace:`p-${'a'.repeat(24)}-${'b'.repeat(24)}`}),answer({...credential,roleId:credential.secretId}),new Response(credential.secretId,{status:503})]){
    mock.mock.mockImplementation(async(_u,o)=>o.method==='GET'?answer({logins:[],canCreateApp:true}):r)
    const before=mock.mock.callCount(); await assert.rejects(client().createApp(rights,empty,paths,draft),e=>!e.message.includes(credential.secretId)); assert.equal(mock.mock.callCount(),before+2)
  }
})

test('one-time view exposes no replay or browser storage action',()=>{
  const markup=renderToStaticMarkup(createElement(OnceOnlyCredential,{credential,dismiss:assert.fail}))
  assert.match(markup,/30 seconds/); assert.match(markup,/Hide credential now/); assert.match(markup,new RegExp(credential.secretId)); assert.doesNotMatch(markup,/href=|<input|<textarea|<form|Show again/)
})

test('revocation independent of create eligibility checks selected ID, path, name and final state',async t=>{
  let response={...login,state:'revoked'}
  const mock=t.mock.method(globalThis,'fetch',async(url,o)=>{
    assert.equal(new URL(url).pathname,`/api/v1/project/${target.pid}/vault/approles/${login.id}/revoke`)
    assert.equal(o.method,'POST'); assert.equal(o.body,'{}'); return answer(response)
  })
  await client().revokeApp({...rights,canRead:false},login)
  for(const change of [{id:'f'.repeat(24)},{path:'other'},{name:'other'},{state:'blocked'}]){response={...login,state:'revoked',...change}; await assert.rejects(client().revokeApp(rights,login))}
  await assert.rejects(client().revokeApp({...rights,canAdmin:false},login)); await assert.rejects(client().revokeApp(rights,{...login,id:'../login'}))
  assert.equal(mock.mock.callCount(),5)
})

test('replacement uses its offer once, keeps one login slot and shows the deadline of the old credential',async t=>{
  const offered={...login,canReplace:true}, previousExpiresAt='2029-01-02T01:02:03Z'
  let response={...credential,id:'8'.repeat(24),previousExpiresAt}
  const mock=t.mock.method(globalThis,'fetch',async(url,o)=>{
    assert.equal(new URL(url).pathname,`/api/v1/project/${target.pid}/vault/approles/${login.id}/replace`)
    assert.equal(o.method,'POST'); assert.equal(o.body,'{"overlapHours":2}'); return answer(response)
  })
  await assert.rejects(client().replaceApp(rights,login,2)); await assert.rejects(client().replaceApp({...rights,canAdmin:false},offered,2))
  for(const hours of [-1,25,1.5,NaN]) await assert.rejects(client().replaceApp(rights,offered,hours))
  assert.equal(mock.mock.callCount(),0)
  assert.deepEqual(await client().replaceApp(rights,offered,2),response)
  assert.match(renderToStaticMarkup(createElement(OnceOnlyCredential,{credential:response,dismiss:assert.fail})),new RegExp(`The old credential stops.*${previousExpiresAt}`))
  for(const change of [{id:login.id},{previousExpiresAt:undefined},{secretId:'other'}]){response={...credential,id:'8'.repeat(24),previousExpiresAt,...change}; await assert.rejects(client().replaceApp(rights,offered,2))}
  assert.equal(mock.mock.callCount(),4)

  const pair={...login,id:'9'.repeat(24),expiresAt:previousExpiresAt,replacedBy:login.id,lastUsedAt:'2028-01-02T01:02:03Z'}
  const others=Array.from({length:18},(_,i)=>({...login,id:String(i).padStart(24,'0'),name:`login-${i}`}))
  let rows=[{...pair,canReplace:true},login,...others]
  mock.mock.mockImplementation(async()=>answer({logins:rows,canCreateApp:true}))
  const list=await client().apps(rights)
  assert.deepEqual(list.logins,[pair,login,...others]); assert.equal(appCreateAllowed(rights,list),true)
  for(const bad of [{replacedBy:'other'},{lastUsedAt:'yesterday'}]){rows=[{...login,...bad}]; await assert.rejects(client().apps(rights))}
})

test('native sessions require admin, project metadata only, and revoke a public handle once',async t=>{
  const {module:{SessionsPanel}} = await runnerImport('./src/pages/vault/SessionsPanel.tsx',options)
  const render = info => renderToStaticMarkup(createElement(SessionsPanel,{info,makeClient:assert.fail,lock:assert.fail}))
  assert.match(render(rights),/List native sessions/)
  assert.doesNotMatch(render({...rights,canAdmin:false}),/List native sessions/)
  const row={id:'b'.repeat(24), kind:'human',principal:'customer',expiresAt:credential.expiresAt,blocked:false}
  let response={sessions:[{...row,accessor:'private',digest:'private',token:'private',email:'private'}]}
  const mock=t.mock.method(globalThis,'fetch',async(url,o)=>{
    const u = new URL(url)
    assert.deepEqual(Object.fromEntries(u.searchParams),{serviceId:target.serviceId,location:target.location})
    assert.equal(u.pathname,`/api/v1/project/${target.pid}/vault/sessions${o.method==='GET'?'':`/${row.id}/revoke`}`)
    assert.equal(o.cache,'no-store')
    if(o.method!=='GET'){assert.equal(o.method,'POST');assert.equal(o.body,'{}')}
    return answer(response)
  })
  for(const stale of [{canAdmin:false},{state:'disabled'},{location:'other'}]){
    await assert.rejects(client().sessions({...rights,...stale}))
    await assert.rejects(client().revokeSession({...rights,...stale},row.id))
  }
  await assert.rejects(client().revokeSession(rights,'b'.repeat(64)))
  assert.equal(mock.mock.callCount(),0)
  assert.deepEqual(await client().sessions(rights),[row])
  response={sessions:[row,row]}; await assert.rejects(client().sessions(rights))
  response={id:row.id}; await client().revokeSession(rights,row.id)
  response={id:'c'.repeat(24)}; await assert.rejects(client().revokeSession(rights,row.id))
  assert.equal(mock.mock.callCount(),4)
})
