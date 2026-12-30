// Vault deliberately does not use apiFetch (401 replay, raw errors), Query or mutation caches.
export type Target = { pid: string; serviceId: string; location: string }
export type Overview = Target & { state: 'ready' | 'disabled'; canRead: boolean; canWrite: boolean; canAdmin: boolean; canEnable?: true;
  secretCount: number; secretLimit: number; keyCount: number; keyLimit: number }
export type Version = { version: number; deleted: boolean; destroyed: boolean }
export type Key = { name: string; latestVersion: number; minDecryptionVersion: number }
export class VaultError extends Error {
  status: number
  constructor(status = 0) { super('Vault request not confirmed'); this.status = status }
}
const record = (v: unknown): v is Record<string, unknown> => !!v && typeof v === 'object' && !Array.isArray(v)
const count = (v: unknown): v is number => typeof v === 'number' && Number.isSafeInteger(v) && v >= 0
const positive = (v: unknown): v is number => count(v) && v > 0
export const segment = (s: unknown): s is string => typeof s === 'string' && /^[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$/.test(s) && !/\s/.test(s)
export const validPath = (s: unknown): s is string => typeof s === 'string' && s.length <= 256 && s.split('/').length <= 8 && s.split('/').every(segment)
const bytes = (s: string) => new TextEncoder().encode(s).length
const fieldsOK = (v: unknown): v is Record<string, string> => record(v) && Object.keys(v).length >= 1 && Object.keys(v).length <= 64 &&
  Object.entries(v).every(([k, x]) => segment(k) && typeof x === 'string') && bytes(JSON.stringify(v)) <= 32768
export function parseFields(text: string) {
  try { const v: unknown = JSON.parse(text); if (fieldsOK(v)) return v } catch { /* never propagate parser snippets */ }
  throw new VaultError(422)
}
export function overview(v: unknown, target: Target): Overview {
  if (!record(v) || !target.pid || !target.location || !target.serviceId || v.serviceId !== target.serviceId || v.location !== target.location ||
    (v.state !== 'ready' && v.state !== 'disabled') || typeof v.canRead !== 'boolean' || typeof v.canWrite !== 'boolean' || typeof v.canAdmin !== 'boolean' ||
    !count(v.secretCount) || !count(v.secretLimit) || !count(v.keyCount) || !count(v.keyLimit)) throw new VaultError()
  return { ...target, state: v.state, canRead: v.canRead, canWrite: v.canWrite, canAdmin: v.canAdmin, secretCount: v.secretCount,
    secretLimit: v.secretLimit, keyCount: v.keyCount, keyLimit: v.keyLimit,
    ...(v.state === 'disabled' && v.canEnable === true ? {canEnable: true} : {}) }
}
// This is the project API's joint authorization + readiness decision, not a local role calculation.
export function enableOffered(info: Overview, target: Target) {
  return info.state === 'disabled' && info.canEnable === true && info.pid === target.pid &&
    info.serviceId === target.serviceId && info.location === target.location
}
const validVersion = (v: unknown): v is Version => record(v) && positive(v.version) && typeof v.deleted === 'boolean' && typeof v.destroyed === 'boolean'
const validKey = (v: unknown): v is Key => record(v) && segment(v.name) && positive(v.latestVersion) && count(v.minDecryptionVersion)
export const cipherOK = (s: unknown): s is string => typeof s === 'string' && s.length > 0 && s.length <= 49152 && !/[^!-~]/.test(s)
// The console accepts canonical padded base64, so binary plaintext survives a round trip unchanged.
export function plaintextOK(v: unknown): v is string {
  if (typeof v !== 'string' || !v.length || v.length > 43692) return false
  try { const raw = atob(v); return raw.length <= 32768 && btoa(raw) === v } catch { return false }
}
export function vaultClient(base: string, target: Target, token: string, signal: AbortSignal) {
  const invalid = (): never => { throw new VaultError(422) }
  async function call(route = '', method = 'GET', body?: unknown, path?: string, expectedStatus?: number) {
    if (!segment(target.pid) || !segment(target.serviceId) || !segment(target.location) || !token || signal.aborted) throw new VaultError()
    const query = new URLSearchParams({serviceId: target.serviceId, location: target.location})
    if (path !== undefined) { if (!validPath(path)) invalid(); query.set('path', path) }
    try {
      const api = new URL(base, globalThis.location?.origin)
      if (api.protocol !== 'https:' || api.username || api.password || api.search || api.hash) throw new VaultError()
      const r = await fetch(`${api.href.replace(/\/$/, '')}/project/${target.pid}/vault${route}?${query}`, { method, signal,
        cache: 'no-store', redirect: 'error', credentials: 'omit', referrerPolicy: 'no-referrer',
        headers: { Authorization: `Bearer ${token}`, ...(body === undefined ? {} : {'Content-Type': 'application/json'}) },
        body: body === undefined ? undefined : JSON.stringify(body) })
      if (!r.ok) throw new VaultError(r.status)
      if (expectedStatus !== undefined && r.status !== expectedStatus) throw new VaultError()
      const env: unknown = await r.json()
      if (signal.aborted || !record(env) || env.errors || !record(env.data)) throw new VaultError()
      return env.data
    } catch (e) { throw e instanceof VaultError ? e : new VaultError() }
  }
  return {
    info: async () => overview(await call(), target),
    enable: async (proof: Overview) => {
      if (!enableOffered(proof, target)) throw new VaultError(403)
      // The user may have left the confirmation open. Recheck this exact target; never follow it elsewhere.
      const fresh = overview(await call(), target)
      if (!enableOffered(fresh, target)) throw new VaultError(409)
      const result = overview(await call('/enable', 'POST', {}, undefined, 200), target)
      if (result.state !== 'ready') throw new VaultError()
      return result
    },
    paths: async () => { const {paths} = await call('/secrets'); if (!Array.isArray(paths) || !paths.every(validPath)) throw new VaultError(); return paths as string[] },
    history: async (path: string) => {
      const {versions, currentVersion} = await call('/versions', 'GET', undefined, path)
      if (!positive(currentVersion) || !Array.isArray(versions) || !versions.every(validVersion)) throw new VaultError()
      return { currentVersion, versions: versions.map(({version, deleted, destroyed}) => ({version, deleted, destroyed})).sort((a,b) => b.version-a.version) }
    },
    save: async (path: string, cas: number, text: string) => {
      if (!validPath(path) || !count(cas)) invalid()
      const r = await call('/secrets', 'PUT', {path, cas, fields: parseFields(text)}); if (r.version !== cas + 1) throw new VaultError()
    },
    reveal: async (path: string, version: number) => {
      if (!validPath(path) || !positive(version)) invalid()
      const r = await call('/reveal', 'POST', {path, version}); if (r.version !== version || !fieldsOK(r.fields)) throw new VaultError()
      return JSON.stringify(r.fields, null, 2)
    },
    versionAction: async (action: 'restore' | 'delete' | 'undelete', path: string, version: number, cas: number) => {
      if (!validPath(path) || !positive(version) || !positive(cas) || version > cas || (action === 'restore' && version >= cas)) invalid()
      const result = await call(`/versions/${action}`, 'POST', action === 'restore' ? {path, version, cas} : {path, version})
      if (result.version !== (action === 'restore' ? cas + 1 : version)) throw new VaultError()
    },
    keys: async () => { const {keys} = await call('/keys'); if (!Array.isArray(keys) || !keys.every(validKey)) throw new VaultError();
      return keys.map(({name, latestVersion, minDecryptionVersion}) => ({name, latestVersion, minDecryptionVersion})) },
    createKey: async (name: string) => { if (!segment(name)) invalid(); const r = await call('/keys', 'POST', {name}); if (!validKey(r) || r.name !== name) throw new VaultError() },
    rotate: async (key: Key) => { if (!validKey(key)) invalid(); const r = await call(`/keys/${key.name}/rotate`, 'POST', {expectedVersion: key.latestVersion});
      if (!validKey(r) || r.name !== key.name || r.latestVersion <= key.latestVersion) throw new VaultError() },
    transit: async (action: 'encrypt' | 'decrypt', name: string, input: string) => {
      if (!segment(name) || !(action === 'encrypt' ? plaintextOK(input) : cipherOK(input))) invalid()
      const r = await call(`/keys/${name}/${action}`, 'POST', action === 'encrypt' ? {plaintext: input} : {ciphertext: input})
      if (action === 'encrypt' && cipherOK(r.ciphertext)) return r.ciphertext
      if (action === 'decrypt' && plaintextOK(r.plaintext)) return r.plaintext
      throw new VaultError()
    },
  }
}
export type VaultClient = ReturnType<typeof vaultClient>
