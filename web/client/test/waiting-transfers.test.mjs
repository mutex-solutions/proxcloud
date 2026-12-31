import assert from 'node:assert/strict'
import test from 'node:test'
const {waitingTransfers} = await import('../src/pages/billing/waitingTransfers.ts').catch(async error => {
  if (!['ERR_NO_TYPESCRIPT', 'ERR_UNKNOWN_FILE_EXTENSION'].includes(error.code)) throw error
  const {runnerImport} = await import('vite')
  return (await runnerImport('./src/pages/billing/waitingTransfers.ts')).module
})

test('only an unconfirmed transfer for this bill warns before a card payment', () => {
  const rows = [{id: 'a', status: 'PENDING', billId: 'b1'}, {id: 'b', status: 'APPROVED', billId: 'b1'},
    {id: 'c', status: 'CANCELLED', billId: 'b1'}, {id: 'd', status: 'PENDING', billId: 'b2'}, {id: 'e', status: 'PENDING'}]
  assert.deepEqual(waitingTransfers(rows, 'b1').map(t => t.id), ['a'])
  assert.deepEqual(waitingTransfers(rows, 'b3'), [])
  assert.deepEqual(waitingTransfers(rows).map(t => t.id), ['a', 'd', 'e'])
  assert.deepEqual(waitingTransfers(undefined, 'b1'), [])
})
