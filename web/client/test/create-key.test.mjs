import assert from 'node:assert/strict'
import test from 'node:test'
import { runnerImport } from 'vite'

globalThis.window = {}
const config = { resolve: { alias: { '@': new URL('../src', import.meta.url).pathname } } }
const { module: { submissionFor, firstTry } } = await runnerImport('./src/lib/create-key.ts', config)

test('the same request keeps its key, a changed one or another provider gets a new one', () => {
  const west = { serviceId: 'a', region: 'west' }
  const first = submissionFor(null, [west, { name: 'orders' }])
  assert.match(first.key, /^[0-9a-f-]{32,36}$/)
  assert.equal(submissionFor(first, [west, { name: 'orders' }]).key, first.key)
  assert.notEqual(submissionFor(first, [west, { name: 'orders-2' }]).key, first.key)
  assert.notEqual(submissionFor(first, [{ ...west, serviceId: 'b' }, { name: 'orders' }]).key, first.key)
  assert.notEqual(submissionFor(null, [west, { name: 'orders' }]).key, first.key)
})

test('only the two refusals of a repeated key speak of the first try', () => {
  assert.equal(firstTry({ status: 409, message: 'A request with this Idempotency-Key is still in progress' }), 'running')
  assert.equal(firstTry({ status: 409, message: 'The create result is uncertain. Check its key and reconcile before creating again' }), 'uncertain')
  assert.equal(firstTry({ status: 409, message: 'Another change of this provider runs' }), undefined)
  assert.equal(firstTry({ status: 503, message: 'The create result is uncertain' }), undefined)
  assert.equal(firstTry(new TypeError('Failed to fetch')), undefined)
})
