import assert from 'node:assert/strict'
import test from 'node:test'
import { runnerImport } from 'vite'

globalThis.window = {}
const config = { resolve: { alias: { '@': new URL('../src', import.meta.url).pathname } } }
const { module: { runnerAccess, runnerProject } } = await runnerImport('./src/lib/runner-console.ts', config)

test('only a project runners-purpose response offers linking; a missing organization does not grant pool access', () => {
  assert.equal(runnerProject('p/2'), '/project/p%2F2')
  for (const value of [undefined, {}, { purpose: 'builds', organization: 'wrong' }, { organization: 'wrong' }, { purpose: 'runners' }]) {
    assert.equal(runnerAccess(value), undefined)
  }
  assert.equal(runnerAccess({ purpose: 'runners', organization: '' }).organization, '')
  assert.equal(runnerAccess({ purpose: 'runners', organization: 'org' }).organization, 'org')
})
