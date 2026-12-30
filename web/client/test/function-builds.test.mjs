import assert from 'node:assert/strict'
import test from 'node:test'
import { runnerImport } from 'vite'
const { module: { emptySource, grantedRepos, offersBuilds, sourceBody } } = await runnerImport('./src/lib/function-builds.ts')

const grant = { purpose: 'builds', installations: [{ id: 12, account: 'demo', repositories: [{ id: 45, full_name: 'demo/api', default_branch: 'stable' }] }] }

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
