import assert from 'node:assert/strict'
import test from 'node:test'
import { runnerImport } from 'vite'

globalThis.window = {}
const config = { resolve: { alias: { '@': new URL('../src', import.meta.url).pathname } } }
const { module: { submissionFor, firstTry, createOnce } } = await runnerImport('./src/lib/create-key.ts', config)

test('the same request keeps its key, a changed one or another provider gets a new one', () => {
  const west = { serviceId: 'a', region: 'west' }
  const first = submissionFor(null, [west, { name: 'orders' }])
  assert.match(first.key, /^[0-9a-f-]{32,36}$/)
  assert.equal(submissionFor(first, [west, { name: 'orders' }]).key, first.key)
  assert.notEqual(submissionFor(first, [west, { name: 'orders-2' }]).key, first.key)
  assert.notEqual(submissionFor(first, [{ ...west, serviceId: 'b' }, { name: 'orders' }]).key, first.key)
  assert.notEqual(submissionFor(null, [west, { name: 'orders' }]).key, first.key)
})

test('only the refusals of a repeated key speak of the first try', () => {
  assert.equal(firstTry({ status: 409, message: 'A request with this Idempotency-Key is still in progress' }), 'running')
  assert.equal(firstTry({ status: 409, message: 'The create result is uncertain. Check its key and reconcile before creating again' }), 'uncertain')
  assert.equal(firstTry({ status: 409, message: 'The request with this Idempotency-Key was completed and the resource it created no longer exists' }), 'gone')
  assert.equal(firstTry({ status: 409, message: 'Another change of this provider runs' }), undefined)
  assert.equal(firstTry({ status: 503, message: 'The create result is uncertain' }), undefined)
  assert.equal(firstTry(new TypeError('Failed to fetch')), undefined)
})

// Each test names its own volumes: the module keeps the keys between them.
function volumes(t) {
  const sent = []
  t.mock.method(globalThis, 'fetch', async (_url, init) => {
    sent.push(new Headers(init.headers).get('Idempotency-Key'))
    return sent.answer()
  })
  const create = name => createOnce('/project/p1/cloud', { method: 'POST', cloud: { serviceId: 'a', region: 'west' }, body: { type: 'VOLUME', data: { name } } })
  return { sent, create }
}
const refuse = (status, message) => () => Response.json({ errors: { code: status, message } }, { status })
const lost = () => { throw new TypeError('Failed to fetch') }
const made = () => Response.json({ data: { id: 'v1' } })
const uncertain = refuse(409, 'The create result is uncertain. Check its key and reconcile before creating again')

test('a create that did not succeed is sent again with its key, and a success ends it', async t => {
  const { sent, create } = volumes(t)
  for (const [first, message] of [
    [lost, /Failed to fetch/],
    [refuse(504, 'Gateway Timeout'), /Gateway Timeout/],
    [refuse(409, 'A request with this Idempotency-Key is still in progress'), /first try of this create still runs/],
    [refuse(409, 'Volume quota exceeded'), /Volume quota exceeded/],
    [refuse(429, 'Too many requests'), /Too many requests/],
  ]) {
    sent.length = 0
    sent.answer = first
    await assert.rejects(create('data'), message)
    sent.answer = made
    await create('other')
    assert.deepEqual(await create('data'), { id: 'v1' })
    await create('data')
    assert.ok(sent.every(Boolean))
    assert.equal(sent[2], sent[0], String(message))
    assert.equal(new Set(sent).size, 3, String(message))
  }
})

test('a first refusal that left a detached volume does not let the same create make a second one', async t => {
  const { sent, create } = volumes(t)
  sent.answer = refuse(409, 'The server did not take the new volume, which is now a detached volume of the server. Attach it when the server has booted, or stop the server first')
  await assert.rejects(create('left'), /now a detached volume/)
  sent.answer = uncertain
  await assert.rejects(create('left'), /may have been created already.*reload this page/)
  await assert.rejects(create('left'), /may have been created already/)
  assert.equal(sent.length, 3)
  assert.equal(new Set(sent).size, 1)
})

test('a refused repeat does not end a create without an answer', async t => {
  const { sent, create } = volumes(t)
  for (const [answer, message] of [
    [lost, /Failed to fetch/],
    [refuse(429, 'Too many requests: slow down and try again in 3 s'), /Too many requests/],
    [refuse(403, 'Forbidden'), /Forbidden/],
    [uncertain, /may have been created already.*reload this page/],
    [uncertain, /may have been created already/],
  ]) {
    sent.answer = answer
    await assert.rejects(create('logs'), message)
  }
  sent.answer = made
  await create('logs')
  assert.equal(new Set(sent).size, 1)
  await create('logs')
  assert.equal(new Set(sent).size, 2)
})

test('a create that was made and deleted since can be made again', async t => {
  const { sent, create } = volumes(t)
  sent.answer = lost
  await assert.rejects(create('tmp'))
  sent.answer = refuse(409, 'The request with this Idempotency-Key was completed and the resource it created no longer exists')
  await assert.rejects(create('tmp'), /no longer exists/)
  sent.answer = made
  await create('tmp')
  assert.equal(sent[1], sent[0])
  assert.notEqual(sent[2], sent[0])
})

test('what is kept of a create that did not succeed does not show its body', async t => {
  const { sent } = volumes(t)
  const kept = []
  const set = Map.prototype.set
  t.mock.method(Map.prototype, 'set', function (key, value) {
    kept.push([key, value])
    return set.call(this, key, value)
  })
  sent.answer = lost
  const url = 'https://images.example.org/a.qcow2?signature=s3cret'
  await assert.rejects(createOnce('/project/p1/cloud', { method: 'POST', body: { type: 'IMAGE', data: { url } } }))
  assert.ok(kept.some(([, value]) => value === sent[0]))
  assert.doesNotMatch(JSON.stringify(kept), /s3cret|images\.example/)
})
