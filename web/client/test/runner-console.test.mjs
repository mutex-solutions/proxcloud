import assert from 'node:assert/strict'
import test from 'node:test'
import { runnerImport } from 'vite'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'

globalThis.window = {}
const config = { resolve: { alias: { '@': new URL('../src', import.meta.url).pathname } } }
const { module: { runnerAccess, runnerProject, changePool, resizePool, poolActions, runnerError, runnerHTTPError, runnerNetworkMode } } = await runnerImport('./src/lib/runner-console.ts', config)
const { module: { RunnerNetworkField, RunnerPoolCard, RunnerRecords, RunnerSizing } } = await runnerImport('./src/pages/platform/RunnerPoolCard.tsx', config)

test('only a project runners-purpose response offers linking; a missing organization does not grant pool access', () => {
  assert.equal(runnerProject('p/2'), '/project/p%2F2')
  for (const value of [undefined, {}, { purpose: 'builds', organization: 'wrong' }, { organization: 'wrong' }, { purpose: 'runners' }]) {
    assert.equal(runnerAccess(value), undefined)
  }
  assert.equal(runnerAccess({ purpose: 'runners', organization: '' }).organization, '')
  assert.equal(runnerAccess({ purpose: 'runners', organization: 'org' }).organization, 'org')
})

test('commands target the selected project and pool; empty accepted responses do not synthesize state', async () => {
  const calls = []
  const send = async (...args) => { calls.push(args) }
  for (const op of ['resume', 'drain', 'delete']) assert.equal(await changePool('p/a', 'r/b', op, send), undefined)
  const base = '/project/p%2Fa/runner-pools/r%2Fb'
  assert.deepEqual(calls, [[base + '/resume', { method: 'POST' }], [base + '/drain', { method: 'POST' }], [base, { method: 'DELETE' }]])
})

test('quota feedback preserves bounded numeric evidence without echoing untrusted diagnostics', () => {
  assert.match(runnerHTTPError(409, 'Quota exceeded for ramMb: 1024 in use, 4096 requested, limit 2048'), /4096 requested, limit 2048/)
  assert.doesNotMatch(runnerHTTPError(409, 'Quota exceeded for ramMb: bearer secret'), /bearer secret/)
  assert.match(runnerHTTPError(503, 'remote provider output'), /Admission unavailable/)
  const refusal = 'Runner network has DHCP, which this location does not offer for runners'
  assert.equal(runnerHTTPError(409, refusal), refusal)
  assert.doesNotMatch(runnerHTTPError(409, 'Runner network <b>secret</b>'), /secret/)
})

const pool = { id: 'r', name: 'build', organization: 'org', group: 'private', flavorId: 'small', serviceId: 'site', minIdle: 0, max: 3,
  assignedWaiting: 2, runsOn: 'runs-on: build', size: { vcpus: 2, ramMb: 8192, diskGb: 40 }, longestMinutes: 60 }
function render(component, props, entries = []) {
  const client = new QueryClient()
  for (const [key, value] of entries) client.setQueryData(key, value)
  const html = renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(component, props)))
  client.clear()
  return html
}

test('render the recorded state separately from pending control; never offer unknown transitions', () => {
  const card = (state, operation) => render(RunnerPoolCard, { pid: 'p', pool: { ...pool, state, operation }, refresh: assert.fail })
  assert.match(card('PAUSED'), /Request resume/)
  assert.match(card('PAUSED', 'RESUME_PENDING'), /Resume pending/)
  assert.doesNotMatch(card('PAUSED', 'RESUME_PENDING'), /Request resume|Delete pool/)
  assert.match(card('PAUSED', 'DELETE_PENDING'), /Quota is retained/)
  assert.doesNotMatch(card('PAUSED', 'DELETE_PENDING'), /Request resume|Delete pool|Drain pool/)
  assert.match(card('ACTIVE'), /Active does not mean a VM is online/)
  assert.match(card('DRAINING'), /until removal is confirmed/)
  assert.match(card('BLOCKED'), /Admission is blocked/)
  assert.deepEqual(poolActions({ state: 'future' }), { resume: false, resize: false, drain: false, remove: false })
  assert.deepEqual(poolActions({ state: 'PAUSED', operation: 'future' }), { resume: false, resize: false, drain: false, remove: false })
  assert.match(card('PAUSED'), /Resize pool/)
  for (const args of [['PAUSED', 'RESUME_PENDING'], ['PAUSED', 'DELETE_PENDING'], ['ACTIVE'], ['DRAINING']]) assert.doesNotMatch(card(...args), /Resize pool/)
})

test('without a connected organization a pool can be drained and deleted, not resumed or resized', () => {
  const card = (state) => render(RunnerPoolCard, { pid: 'p', pool: { ...pool, state }, linked: false, refresh: assert.fail })
  assert.match(card('ACTIVE'), /Drain pool/)
  assert.match(card('PAUSED'), /Delete pool/)
  assert.doesNotMatch(card('PAUSED'), /Request resume|Resize pool/)
})

test('a resize sends the sizing only, with the identity of the stored pool', async () => {
  const calls = []
  const next = { ...pool, id: 'other', name: 'other', organization: 'other', group: 'other', serviceId: 'other', flavorId: 'large', minIdle: 1, max: 5, longestMinutes: 1440 }
  await resizePool('p', { ...pool, state: 'PAUSED' }, next, async (...args) => { calls.push(args) })
  assert.deepEqual(calls, [['/project/p/runner-pools/r', { method: 'PUT', body: { name: 'build', organization: 'org', group: 'private', serviceId: 'site', flavorId: 'large', minIdle: 1, max: 5, longestMinutes: 1440 } }]])
  // Without its network the server would move the pool to the isolated one.
  await resizePool('p', { ...pool, networkId: 'v1' }, { ...next, networkId: 'v2' }, async (...args) => { calls.push(args) })
  assert.equal(calls[1][1].body.networkId, 'v1')
})

test('the sizing form offers at most 24 hours and explains the cutoff before a submission', () => {
  const html = render(RunnerSizing, { id: 'x', plan: pool, flavors: [{ id: 'small', name: 'Small', disk: 40 }], onChange: assert.fail })
  assert.match(html, /id="x-longestMinutes"[^>]*max="1440"|max="1440"[^>]*id="x-longestMinutes"/)
  assert.match(html, /30 more minutes/)
  assert.match(html, /cut off/)
  assert.match(html, /recorded as lost and is not billed/)
})

test('a project network is offered only by the site, never chosen by default, and warns before the choice counts', () => {
  const fixed = { id: '1', externalId: 'v1', data: { network: { name: 'app', dhcp: false } } }
  const auto = { id: '2', externalId: 'v2', data: { network: { name: 'lan', dhcp: true } } }
  assert.deepEqual([fixed, auto].map(runnerNetworkMode), ['project-static', 'project-dhcp'])
  const field = (value, networks) => render(RunnerNetworkField, { value, networks, onChange: assert.fail })
  assert.equal(field(undefined, []), '')
  const none = field(undefined, [fixed, auto])
  assert.match(none, /<option value="" selected="">Isolated runner network/)
  assert.doesNotMatch(none, /role="note"/)
  const project = field('v1', [fixed, auto])
  assert.match(project, /<option value="v1" selected="">Project network app/)
  assert.match(project, /pull requests from forks.*reach the servers of this project\. Jobs have root access/)
  assert.doesNotMatch(project, /use their addresses/)
  assert.match(field('v2', [fixed, auto]), /reach the servers of this project and can use their addresses/)
  // A chosen network that is offered no more stays visible; it never turns into the isolated one on the screen alone.
  assert.match(field('v2', [fixed]), /<option value="v2" selected="">No longer offered/)
})

test('a pool on a project network says what its jobs can reach', () => {
  const card = (extra) => render(RunnerPoolCard, { pid: 'p', pool: { ...pool, state: 'PAUSED', ...extra }, refresh: assert.fail })
  assert.doesNotMatch(card({}), /Project network/)
  assert.match(card({ networkId: 'v1', networkMode: 'project-static' }), /can reach the servers of this project\./)
  assert.match(card({ networkId: 'v1', networkMode: 'project-dhcp' }), /can use their addresses/)
})

test('slot and job evidence is scoped to project and pool, escaped, and not an invoice', () => {
  const entries = [
    [['runner-pools', 'p', 'r', 'vms'], [{ id: '<vm>', state: 'REMOVING', reservedAt: 't1', deadline: 't2' }]],
    [['runner-pools', 'p', 'r', 'jobs'], [{ vmId: 'vm', job: { jobId: '<job>', completed: false, lost: true }, provenMinutes: 0 }]],
    [['runner-pools', 'other', 'r', 'jobs'], [{ vmId: 'vm', job: { jobId: 'secret-other-project' }, provenMinutes: 9 }]],
  ]
  const html = render(RunnerRecords, { pid: 'p', id: 'r' }, entries)
  assert.match(html, /&lt;vm&gt;/)
  assert.match(html, /REMOVING/)
  assert.match(html, /&lt;job&gt;/)
  assert.match(html, /Lost/)
  assert.match(html, /Execution time unverified/)
  assert.doesNotMatch(html, /Verified execution: 0 min/)
  assert.match(html, /not an invoice/)
  assert.doesNotMatch(html, /secret-other-project/)
  assert.doesNotMatch(runnerError(new Error('raw credential diagnostic')), /credential diagnostic/)
})

test('only completed, non-lost jobs show a positive verified interval', () => {
  const record = (completed, lost, provenMinutes) => render(RunnerRecords, { pid: 'p', id: 'r' }, [
    [['runner-pools', 'p', 'r', 'jobs'], [{ vmId: 'vm', job: { jobId: 'j1', completed, lost }, provenMinutes }]],
  ])
  assert.match(record(true, false, 2), /Verified execution: 2 min/)
  for (const args of [[true, false, 0], [false, false, 3], [true, true, 3], [true, false, -1], [true, false, 1.5]]) {
    assert.match(record(...args), /Execution time unverified/)
  }
})

test('a job shows its result, run, wait and disk I/O; what was not measured is unknown', () => {
  const record = (job) => render(RunnerRecords, { pid: 'p', id: 'r' }, [
    [['runner-pools', 'p', 'r', 'jobs'], [{ vmId: 'vm', job: { runId: 77, jobId: 'j1', completed: true, lost: false, ...job }, provenMinutes: 0 }]],
  ])
  const known = record({ repository: 'acme/.github', result: 'failed', waitSeconds: 0, io: { readBytes: 3 * 1024 ** 3, writtenBytes: 0 } })
  assert.match(known, /href="https:\/\/github\.com\/acme\/\.github\/actions\/runs\/77"/)
  assert.match(known, /Result: failed/)
  assert.match(known, /Waited: 0 s/)
  assert.match(known, /3 GiB read, 0 B written/)
  assert.doesNotMatch(known, /unknown/)
  const unknown = record({})
  assert.match(unknown, /Completed, result unknown/)
  assert.match(unknown, /Waited: unknown/)
  assert.match(unknown, /during the job: unknown/)
  assert.doesNotMatch(unknown, /github\.com/)
  assert.match(record({ lost: true, result: 'failed' }), /Lost/)
})

test('a pool shows its VMs by state, why it gets no more, and where its spend is', () => {
  const card = (extra) => render(RunnerPoolCard, { pid: 'p/a', pool: { ...pool, state: 'ACTIVE', ...extra }, refresh: assert.fail })
  assert.match(card({ vms: { starting: 1, idle: 0, busy: 2, removing: 0 } }), /1 starting · 0 idle · 2 busy · 0 removing, of 3/)
  assert.doesNotMatch(card({}), /No more VMs|All VM slots/)
  assert.match(card({ capacityReason: 'max' }), /All VM slots of this pool are in use/)
  assert.match(card({ capacityReason: 'node' }), /CPU or memory/)
  assert.match(card({ capacityReason: 'storage' }), /storage is full/)
  assert.match(card({ capacityReason: 'address' }), /Free an address/)
  assert.match(card({ capacityReason: 'site' }), /runner limit/)
  assert.match(card({ capacityReason: 'future' }), /No more VMs can start now/)
  assert.match(card({}), /href="\/p\/p%2Fa\/billing\/history"/)
})
