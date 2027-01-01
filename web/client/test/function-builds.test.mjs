import assert from 'node:assert/strict'
import test from 'node:test'
import { runnerImport } from 'vite'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
const { module: { emptySource, grantedRepos, offersBuildpacks, offersBuilds, sourceBody } } = await runnerImport('./src/lib/function-builds.ts')
globalThis.window = {}
const config = { resolve: { alias: { '@': new URL('../src', import.meta.url).pathname } } }
const { module: { FunctionBuilds, AttemptLogs } } = await runnerImport('./src/pages/platform/FunctionBuilds.tsx', config)
const { module: { BuildSourceFields } } = await runnerImport('./src/pages/platform/BuildSourceFields.tsx', config)
const { module: { requestBuildChange } } = await runnerImport('./src/pages/platform/useFunctionBuilds.ts', config)

const grant = { purpose: 'builds', installations: [{ id: 12, account: 'demo', repositories: [{ id: 45, full_name: 'demo/api', default_branch: 'stable' }] }] }

test('manual build has no body; source and tag changes use separate function PATCHes', () => {
  const calls = []
  const send = (...args) => calls.push(args)
  const source = { ...emptySource, linkId: '12', repositoryId: 45, branch: 'main' }
  const base = '/project/project%2Ffixture/functions/fn-1'
  for (const op of ['manual', 'save', 'disconnect', 'endFollow']) requestBuildChange('project/fixture', 'fn-1', op, source, send)
  assert.throws(() => requestBuildChange('p', 'fn', 'save', undefined, send))
  assert.deepEqual(calls, [[base + '/builds', { method: 'POST' }], [base, { method: 'PATCH', body: { source } }],
    [base, { method: 'PATCH', body: { source: null } }], [base, { method: 'PATCH', body: { imageFollow: null } }]])
})

test('linking alone never enables creation, and explicit project disable overrides cached history', () => {
  assert.equal(offersBuilds(grant), false)
  assert.equal(offersBuilds(grant, true), true)
  assert.equal(offersBuilds({ ...grant, buildsEnabled: false }, true), false)
  assert.equal(offersBuilds({ ...grant, buildsEnabled: true }), true)
  assert.equal(offersBuilds(undefined, true), false)
  assert.equal(offersBuilds({ ...grant, purpose: 'runners', buildsEnabled: true }, true), false)
})

test('only the current installation/repository pair can be saved; never echo view-only fields', () => {
  const source = { ...emptySource, linkId: '12', repositoryId: 45, branch: ' stable ', dockerfile: '', paused: true, head: 'old' }
  assert.deepEqual(sourceBody(grant, source), { linkId: '12', repositoryId: 45, branch: 'stable', rootDir: '', dockerfile: 'Dockerfile', autoDeploy: false })
  assert.equal(sourceBody({ ...grant, installations: null }, source), undefined)
  assert.equal(sourceBody(grant, { ...source, linkId: '13' }), undefined)
  assert.equal(sourceBody(grant, { ...source, repositoryId: 1 }), undefined)
  assert.equal(sourceBody(grant, { ...source, branch: ' ' }), undefined)
  assert.deepEqual(grantedRepos({ ...grant, installations: [{ ...grant.installations[0], id: 2 ** 54 }] }), [])
})

test('Buildpacks writes only its method, with a current grant and an offer at the selected service', () => {
  const current = { ...grant, buildsEnabled: true }
  const services = { one: { buildpacks: true }, two: { buildpacks: false }, legacy: {} }
  const offered = (serviceId, g = current) => offersBuildpacks(g, services[serviceId])
  const draft = { ...emptySource, linkId: '12', repositoryId: 45, branch: ' stable ', rootDir: ' app ', dockerfile: 'Old.Dockerfile', buildMethod: 'buildpacks' }
  const body = sourceBody(current, draft, offered('one'))
  assert.equal(JSON.stringify(body), '{"linkId":"12","repositoryId":45,"branch":"stable","rootDir":"app","buildMethod":"buildpacks","autoDeploy":false}')
  const dockerfile = { ...draft, buildMethod: undefined }
  assert.equal(JSON.stringify(sourceBody(current, dockerfile)), '{"linkId":"12","repositoryId":45,"branch":"stable","rootDir":"app","dockerfile":"Old.Dockerfile","autoDeploy":false}')
  for (const id of ['two', 'legacy', 'unknown']) {
    assert.equal(offered(id), false)
    assert.equal(sourceBody(current, draft, offered(id)), undefined)
  }
  assert.equal(offersBuildpacks(undefined, services.one), false)
  assert.equal(offered('one', grant), false)
  assert.equal(offered('one', { ...current, buildsEnabled: false }), false)
  assert.equal(sourceBody({ ...current, installations: [] }, draft, true), undefined)
  assert.equal(draft.buildMethod, 'buildpacks')
})

// Render against isolated QueryClients; no API server, GitHub connection or worker.
function render(component, props, entries = []) {
  const client = new QueryClient()
  for (const [key, data] of entries) client.setQueryData(key, data)
  const html = renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(component, props)))
  client.clear()
  return html
}

test('build states stay separate from the serving deployment, and grant loss blocks retry', () => {
  const source = { ...emptySource, linkId: '12', repositoryId: 45, repository: 'demo/api', branch: 'stable', paused: true }
  const props = { pid: 'p', fn: { id: 'fn', image: 'registry.example/api', source, currentDeployment: { id: 'other' } }, grant,
    history: { data: [{ ...source, id: 'b', state: 'FAILED', trigger: 'manual', commit: 'abc123', reason: '<failed>', digest: 'sha256:fixture', deploymentId: 'd', createdAt: '2026-12-30T12:00:00Z' }] }, refresh: assert.fail, deployments: assert.fail }
  const html = render(FunctionBuilds, props)
  assert.match(html, /Resume and build latest/)
  assert.match(html, /&lt;failed&gt;/)
  assert.match(html, /sha256:fixture/)
  assert.match(html, /View deployments/)
  assert.doesNotMatch(html, / · serving/)
  const revoked = render(FunctionBuilds, { ...props, grant: { ...grant, installations: [] } })
  assert.match(revoked, /no longer in the project/)
  assert.match(revoked, /<button[^>]*disabled[^>]*>Resume and build latest/)
  // The way back to an image needs neither a grant nor the history.
  for (const lost of [{ ...props, grant: { ...grant, installations: [] } }, { ...props, grant: undefined }, { ...props, grant: { ...grant, buildsEnabled: false }, history: { isError: true, error: new Error('Unavailable') } }]) {
    const html = render(FunctionBuilds, lost)
    assert.match(html, /<button(?![^>]*\sdisabled=)[^>]*>Disconnect source/)
    assert.match(html, /<button[^>]*\sdisabled=[^>]*>Resume and build latest/)
  }
  const error = render(FunctionBuilds, { ...props, history: { ...props.history, isError: true, error: new Error('Unavailable') } })
  assert.match(error, /Unavailable/)
  assert.doesNotMatch(error, /No builds recorded|sha256:fixture/)
})

test('method picker preserves a stale draft without offering it on an unsupported site', () => {
  const props = { pid: 'p', grant: { ...grant, buildsEnabled: true }, value: emptySource, change: assert.fail }
  const legacy = render(BuildSourceFields, { ...props, buildpacksOffered: false })
  assert.doesNotMatch(legacy, /fn-source-method|Buildpacks/)
  assert.match(legacy, /Dockerfile path/)
  const offered = render(BuildSourceFields, { ...props, buildpacksOffered: true })
  assert.match(offered, /<label[^>]*for="fn-source-method"[^>]*>Build method/)
  assert.match(offered, /<option value="dockerfile" selected="">Dockerfile/)
  assert.match(offered, />Buildpacks \(no Dockerfile\)</)
  const selected = { ...props, value: { ...emptySource, buildMethod: 'buildpacks' } }
  const stale = render(BuildSourceFields, { ...selected, buildpacksOffered: false })
  assert.match(stale, /<option[^>]*disabled=""[^>]*selected=""[^>]*>Buildpacks/)
  assert.match(stale, /role="alert"[^>]*>Buildpacks are not available/)
  assert.doesNotMatch(stale, /Dockerfile path/)
  assert.match(render(BuildSourceFields, { ...selected, buildpacksOffered: true }), /0\.0\.0\.0:\$PORT.*1024 MiB/)
})

test('Buildpacks opt-out keeps saved source, history and deployment access but blocks Build latest', () => {
  const source = { ...emptySource, linkId: '12', repositoryId: 45, repository: 'demo/api', branch: 'stable', dockerfile: '', buildMethod: 'buildpacks' }
  const props = { pid: 'p', fn: { id: 'fn', image: 'registry.example/api', source }, grant: { ...grant, buildsEnabled: true },
    history: { data: [{ ...source, id: 'b', state: 'DEPLOYED', trigger: 'manual', commit: 'abc123', deploymentId: 'd', createdAt: '2026-12-30T12:00:00Z' }] }, refresh: assert.fail, deployments: assert.fail }
  assert.match(render(FunctionBuilds, { ...props, buildpacksOffered: true }), /<button(?![^>]*\sdisabled=)[^>]*>Build latest commit/)
  const off = render(FunctionBuilds, { ...props, buildpacksOffered: false })
  assert.match(off, /Context: repository root · Buildpacks/)
  assert.match(off, /Buildpacks · manual/)
  assert.match(off, /<button[^>]*\sdisabled=[^>]*>Build latest commit/)
  for (const action of ['Edit source', 'Disconnect source', 'View deployments']) {
    assert.match(off, new RegExp(`<button(?![^>]*\\sdisabled=)[^>]*>${action}`))
  }
})

test('attempts distinguish pending, partial loss and truncation, and logs render as text', () => {
  const key = ['function-build-log', 'p', 'fn', 'b']
  const html = render(AttemptLogs, { pid: 'p', fn: 'fn', build: 'b' }, [[key, { attempts: [
    { archived: true, lost: true, stages: [{ phase: 'kaniko', text: '<img src=x>', truncated: true }] },
    { archived: false, lost: false, stages: null },
  ] }], [['function-build-log', 'other', 'fn', 'b'], { attempts: [{ archived: true, stages: [{ phase: 'push', text: 'other-project-log' }] }] }]])
  assert.match(html, /Attempt 2/)
  assert.match(html, /have not been archived/)
  assert.match(html, /stage logs were lost/)
  assert.match(html, /kaniko · truncated/)
  assert.match(html, /&lt;img src=x&gt;/)
  assert.doesNotMatch(html, /other-project-log/)
})
