// Vault deliberately does not use apiFetch (401 replay, raw errors), Query or mutation caches.
export type Target = { pid: string; serviceId: string; location: string }
export type Overview = Target & { state: 'ready' | 'disabled' | 'pending' | 'unavailable' | 'review' | 'removing'; canRead: boolean; canWrite: boolean; canAdmin: boolean; canEnable?: true; canRemove?: true; canReview?: true;
  secretCount: number; secretLimit: number; keyCount: number; keyLimit: number } & OverviewDetails
// Absent means not known, or not for this caller. It is never a zero.
export type OverviewDetails = { price?: {secretHour: string; keyHour: string; currency?: string}; measuredAt?: string; measuredStale?: true; backupAt?: string; backupStale?: true;
  voters?: number; nextLoginExpiry?: string; connection?: Connection }
export type Connection = { address: string; namespace: string; region: string; kvMount: string; transitMount: string; consoleUrl?: string }
export type CLIToken = { token: string; expiresAt: string; write: boolean }
export type Version = { version: number; deleted: boolean; destroyed: boolean }
export type History = { currentVersion: number; versions: Version[]; itemId?: string }
export type Key = { name: string; latestVersion: number; minDecryptionVersion: number }
export type VersionChange = {name: string; recorded: number; restored: number}
export type ReviewMember = {id: string; name: string; canRead: boolean; canWrite: boolean; canAdmin: boolean}
export type Review = {usable: boolean; lostSecrets: string[]; changedSecrets: VersionChange[]; unknownSecrets: string[]; lostKeys: string[]; changedKeys: VersionChange[]; unknownKeys: string[];
  members: ReviewMember[]; endedLogins: string[]; digest: string}
export type NativeSession = {id: string; kind: 'app' | 'human'; principal: string; expiresAt: string; blocked: boolean}
export type AppLogin = {id: string; name: string; path: string; state: 'pending' | 'active' | 'expired' | 'blocked' | 'revoked'; expiresAt?: string; expiryWarningDays?: 1 | 14; lastUsedAt?: string; replacedBy?: string; canReplace?: true; creatorDeparted?: true; policy?: string; kubernetes?: KubernetesGrant}
export type KubernetesAccount = {clusterId: string; namespace: string; serviceAccount: string; fields?: string[]}
export type KubernetesGrant = Omit<KubernetesAccount,'fields'> & {role: string; audience: string; vaultNamespace: string; esoYaml?: string}
export type AppList = Target & {logins: AppLogin[]; canCreateApp: boolean}
export type AppCredential = {id: string; roleId: string; secretId: string; namespace: string; expiresAt: string; previousExpiresAt?: string}
export type AppGrant = {kind: 'kv-path' | 'kv-prefix' | 'transit'; read?: boolean; list?: boolean; update?: boolean; encrypt?: boolean; decrypt?: boolean}
export type AppDraft = {name: string; path: string; days: number; kubernetes?: KubernetesAccount; grant?: AppGrant}
// The answers of the API that are shown, each compared with this copy. Any other error text is dropped unread.
export const noNewData = 'This Vault takes no new data at the moment. What it holds can still be read. Try again later or ask your platform operator'
export const rotatedLately = 'This key was rotated less than an hour ago. Wait until the hour is over, then rotate it again'
const answers: Record<number, string> = {503: noNewData, 409: rotatedLately}
export class VaultError extends Error {
  status: number
  answer: string
  constructor(status = 0, answer = '') { super('Vault request not confirmed'); this.status = status; this.answer = answer }
}
const record = (v: unknown): v is Record<string, unknown> => !!v && typeof v === 'object' && !Array.isArray(v)
const count = (v: unknown): v is number => typeof v === 'number' && Number.isSafeInteger(v) && v >= 0
const positive = (v: unknown): v is number => count(v) && v > 0
export const segment = (s: unknown): s is string => typeof s === 'string' && /^[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$/.test(s) && !/\s/.test(s)
// Vault cannot hold a key whose name starts or ends with a hyphen or a dot.
export const newKeyName = (s: unknown): s is string => segment(s) && /^\w(?:.*\w)?$/.test(s)
export const validPath = (s: unknown): s is string => typeof s === 'string' && s.length <= 256 && s.split('/').length <= 8 && s.split('/').every(segment)
const objectID = (s: unknown): s is string => typeof s === 'string' && s.length === 24 && !/[^a-f0-9]/.test(s)
const uuid = (s: unknown): s is string => typeof s === 'string' && s.length === 36 && /^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$/i.test(s)
const timestamp = (s: unknown): s is string => typeof s === 'string' && /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?(?:Z|[+-]\d\d:\d\d)$/.test(s) && !/\s/.test(s) && Number.isFinite(Date.parse(s))
const label = (s: unknown): s is string => typeof s === 'string' && /^[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?$/.test(s) && !/\s/.test(s)
const kubernetesAccount = (v: unknown): v is KubernetesAccount & Record<string, unknown> => record(v) && typeof v.clusterId === 'string' && /^[A-Za-z0-9_-]{1,128}$/.test(v.clusterId) &&
  label(v.namespace) && label(v.serviceAccount)
function loginMetadata(v: unknown): AppLogin {
  if (!record(v) || !objectID(v.id) || !segment(v.name) || !validPath(v.path) ||
    !(v.state === 'pending' || v.state === 'active' || v.state === 'expired' || v.state === 'blocked' || v.state === 'revoked') ||
    (v.expiresAt !== undefined && !timestamp(v.expiresAt)) || (v.lastUsedAt !== undefined && !timestamp(v.lastUsedAt)) ||
    (v.replacedBy !== undefined && !objectID(v.replacedBy))) throw new VaultError()
  const login: AppLogin = {id:v.id, name:v.name, path:v.path, state:v.state, ...(timestamp(v.expiresAt) ? {expiresAt:v.expiresAt} : {}),
    ...(timestamp(v.lastUsedAt) ? {lastUsedAt:v.lastUsedAt} : {}), ...(objectID(v.replacedBy) ? {replacedBy:v.replacedBy} : {})}
  if (v.creatorDeparted === true) login.creatorDeparted = true
  if (typeof v.policy === 'string') login.policy = v.policy
  if (login.state === 'active' && !login.replacedBy && v.canReplace === true) login.canReplace = true
  if (login.state === 'active' && login.expiresAt && (v.expiryWarningDays === 1 || v.expiryWarningDays === 14)) {
    login.expiryWarningDays = v.expiryWarningDays
  }
  if (v.kubernetes !== undefined) {
    const k = v.kubernetes
    if (!kubernetesAccount(k) || k.role !== login.id || !label(k.audience) ||
      !vaultNamespace(k.vaultNamespace)) throw new VaultError()
    login.kubernetes = {clusterId:k.clusterId, namespace:k.namespace, serviceAccount:k.serviceAccount, role:login.id, audience:k.audience, vaultNamespace:k.vaultNamespace}
  }
  return login
}
export function appExpiryWarning(login: AppLogin) {
  if (login.state !== 'active' || !login.expiresAt) return
  if (login.expiryWarningDays === 1) return 'Expires within 24 hours. Replace this login now.'
  if (login.expiryWarningDays === 14) return 'Expires within 14 days. Plan a replacement before it expires.'
}
// A login and its replacement share one name and one of the 20 slots.
const loginNames = (list: AppList) => new Set(list.logins.map(l => l.name)).size
export function appCreateAllowed(info: Overview, list?: AppList) {
  return info.state === 'ready' && info.canAdmin === true && info.canRead === true && list?.canCreateApp === true &&
    list.pid === info.pid && list.serviceId === info.serviceId && list.location === info.location && loginNames(list) < 20
}
const appInput = ({name, path, days, grant, kubernetes}: AppDraft) => ({name, path, days, grant, kubernetes})
export const validOverlap = (hours: number) => Number.isInteger(hours) && hours >= 0 && hours <= 24
// ESO manifests copy fields of one secret, so only such a grant has them.
export const readsExactPath = (grant?: AppGrant) => !grant || grant.kind === 'kv-path' && !!grant.read
export function validAppDraft(draft: AppDraft, list: AppList, paths: string[]) {
  const {grant, path} = draft
  const fields = draft.kubernetes?.fields
  if (fields !== undefined && (!readsExactPath(grant) || !Array.isArray(fields) || !fields.length || fields.length > 64 || !fields.every(segment) || new Set(fields).size !== fields.length)) return false
  const validGrant = !grant ? paths.includes(path) : grant.kind === 'transit'
    ? segment(path) && (grant.encrypt || grant.decrypt) && !(grant.read || grant.list || grant.update)
    : (grant.kind === 'kv-path' || grant.kind === 'kv-prefix') && !(grant.encrypt || grant.decrypt) &&
      (grant.read || grant.update || grant.kind === 'kv-prefix' && grant.list) && (grant.kind === 'kv-prefix' ? validPath(`${path}/a`) : !grant.list && paths.includes(path))
  return segment(draft.name) && !list.logins.some(r => r.name === draft.name) && validPath(path) && !!validGrant &&
    Number.isInteger(draft.days) && draft.days >= 1 && draft.days <= 365 && (draft.kubernetes === undefined || kubernetesAccount(draft.kubernetes))
}
const bytes = (s: string) => new TextEncoder().encode(s).length
const fieldsOK = (v: unknown): v is Record<string, string> => record(v) && Object.keys(v).length >= 1 && Object.keys(v).length <= 64 &&
  Object.entries(v).every(([k, x]) => segment(k) && typeof x === 'string') && bytes(JSON.stringify(v)) <= 32768
export function parseFields(text: string) {
  try { const v: unknown = JSON.parse(text); if (fieldsOK(v)) return v } catch { /* never propagate parser snippets */ }
  throw new VaultError(422)
}
const vaultNamespace = (s: unknown): s is string => typeof s === 'string' && /^p-[a-f0-9]{24}-[a-f0-9]{24}$/.test(s)
const amount = (s: unknown): s is string => typeof s === 'string' && /^\d{1,12}(?:\.\d{1,30})?$/.test(s)
function overviewDetails(v: Record<string, unknown>, target: Target): OverviewDetails {
  const {price, connection, voters} = v
  if ([v.measuredAt, v.backupAt, v.nextLoginExpiry].some(t => t !== undefined && !timestamp(t)) || (voters !== undefined && !positive(voters))) throw new VaultError()
  if (price !== undefined && (!record(price) || !amount(price.secretHour) || !amount(price.keyHour) ||
    (price.currency !== undefined && !(typeof price.currency === 'string' && /^[A-Z]{3}$/.test(price.currency))))) throw new VaultError()
  if (connection !== undefined && (!record(connection) || typeof connection.address !== 'string' || !/^https:\/\/[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?$/.test(connection.address) ||
    !vaultNamespace(connection.namespace) || !connection.namespace.startsWith(`p-${target.pid}-`) || !segment(connection.region) || !segment(connection.kvMount) || !segment(connection.transitMount) ||
    // Never a link to another place or with anything else in it.
    (connection.consoleUrl !== undefined && connection.consoleUrl !== `${connection.address}/ui/vault/auth?namespace=${connection.namespace}&with=oidc%2F`))) throw new VaultError()
  const p = price as OverviewDetails['price'], c = connection as Connection | undefined
  return {...(p && {price: {secretHour: p.secretHour, keyHour: p.keyHour, ...(p.currency && {currency: p.currency})}}),
    ...(timestamp(v.measuredAt) && {measuredAt: v.measuredAt}), ...(v.measuredStale === true && {measuredStale: true}),
    ...(timestamp(v.backupAt) && {backupAt: v.backupAt}), ...(v.backupStale === true && {backupStale: true}),
    ...(positive(voters) && {voters}), ...(timestamp(v.nextLoginExpiry) && {nextLoginExpiry: v.nextLoginExpiry}),
    ...(c && {connection: {address: c.address, namespace: c.namespace, region: c.region, kvMount: c.kvMount, transitMount: c.transitMount, ...(c.consoleUrl && {consoleUrl: c.consoleUrl})}})}
}
export function overview(v: unknown, target: Target): Overview {
  if (!record(v) || !target.pid || !target.location || !target.serviceId || v.serviceId !== target.serviceId || v.location !== target.location ||
    (v.state !== 'ready' && v.state !== 'disabled' && v.state !== 'pending' && v.state !== 'unavailable' && v.state !== 'review' && v.state !== 'removing') || typeof v.canRead !== 'boolean' || typeof v.canWrite !== 'boolean' || typeof v.canAdmin !== 'boolean' ||
    !count(v.secretCount) || !count(v.secretLimit) || !count(v.keyCount) || !count(v.keyLimit)) throw new VaultError()
  return { ...target, state: v.state, canRead: v.canRead, canWrite: v.canWrite, canAdmin: v.canAdmin, secretCount: v.secretCount,
    secretLimit: v.secretLimit, keyCount: v.keyCount, keyLimit: v.keyLimit,
    ...((v.state === 'disabled' || v.state === 'pending') && v.canEnable === true ? {canEnable: true} : {}),
    ...(v.state !== 'removing' && v.canRemove === true ? {canRemove: true} : {}),
    ...(v.state === 'review' && v.canReview === true ? {canReview: true} : {}), ...overviewDetails(v, target) }
}
// This is the project API's joint authorization + readiness decision, not a local role calculation.
export function enableOffered(info: Overview, target: Target) {
  return (info.state === 'disabled' || info.state === 'pending') && info.canEnable === true && info.pid === target.pid &&
    info.serviceId === target.serviceId && info.location === target.location
}
const names = (v: unknown, ok: (s: unknown) => s is string): string[] => {
  if (!Array.isArray(v) || !v.every(ok)) throw new VaultError()
  return v
}
const changes = (v: unknown, ok: (s: unknown) => s is string): VersionChange[] => {
  if (!Array.isArray(v)) throw new VaultError()
  return v.map((c: unknown) => {
    if (!record(c) || !ok(c.name) || !count(c.recorded) || !positive(c.restored)) throw new VaultError()
    return {name: c.name, recorded: c.recorded, restored: c.restored}
  })
}
const digestOK = (s: unknown): s is string => typeof s === 'string' && /^[a-f0-9]{64}$/.test(s) && s.length === 64
const validVersion = (v: unknown): v is Version => record(v) && positive(v.version) && typeof v.deleted === 'boolean' && typeof v.destroyed === 'boolean'
const validKey = (v: unknown): v is Key => record(v) && segment(v.name) && positive(v.latestVersion) && positive(v.minDecryptionVersion) && v.minDecryptionVersion <= v.latestVersion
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
      const answer = answers[r.status]
      if (answer) {
        const env: unknown = await r.json().catch(() => null)
        throw new VaultError(r.status, record(env) && record(env.errors) && env.errors.message === answer ? answer : '')
      }
      if (!r.ok) throw new VaultError(r.status)
      if (expectedStatus !== undefined && r.status !== expectedStatus) throw new VaultError()
      const env: unknown = await r.json()
      if (signal.aborted || !record(env) || env.errors || !record(env.data)) throw new VaultError()
      return env.data
    } catch (e) { throw e instanceof VaultError ? e : new VaultError() }
  }
  const adminProof = (info: Overview) => info.state === 'ready' && info.canAdmin === true && info.pid === target.pid &&
    info.serviceId === target.serviceId && info.location === target.location
  const reviewProof = (info: Overview) => info.state === 'review' && info.canReview === true && info.pid === target.pid &&
    info.serviceId === target.serviceId && info.location === target.location
  const secrets = async () => { const r = await call('/secrets'); return {paths: names(r.paths, validPath), quarantined: names(r.quarantined ?? [], validPath)} }
  const keyring = async () => {
    const r = await call('/keys')
    if (!Array.isArray(r.keys) || !r.keys.every(validKey)) throw new VaultError()
    return {keys: r.keys.map(({name, latestVersion, minDecryptionVersion}) => ({name, latestVersion, minDecryptionVersion})), quarantined: names(r.quarantined ?? [], segment)}
  }
  const apps = async (info: Overview): Promise<AppList> => {
    if (!adminProof(info)) throw new VaultError(403)
    const r = await call('/approles', 'GET', undefined, undefined, 200)
    if (!Array.isArray(r.logins) || r.logins.length > 40) throw new VaultError()
    const logins = r.logins.map(loginMetadata)
    if (new Set(logins.map(l => l.id)).size !== logins.length || logins.some(l => l.state === 'revoked')) throw new VaultError()
    return {...target, logins, canCreateApp:r.canCreateApp === true}
  }
  const issued = (r: Record<string, unknown>): AppCredential => {
    const prefix = `p-${target.pid}-`
    if (!objectID(r.id) || !uuid(r.roleId) || !uuid(r.secretId) || r.roleId === r.secretId || !timestamp(r.expiresAt) ||
      typeof r.namespace !== 'string' || !r.namespace.startsWith(prefix) || !objectID(target.pid) ||
      !objectID(r.namespace.slice(prefix.length))) throw new VaultError()
    return {id:r.id,roleId:r.roleId,secretId:r.secretId,namespace:r.namespace,expiresAt:r.expiresAt}
  }
  return {
    info: async () => overview(await call(), target),
    apps,
    sessions: async (info: Overview): Promise<NativeSession[]> => {
      if (!adminProof(info)) throw new VaultError(403)
      const {sessions} = await call('/sessions', 'GET', undefined, undefined, 200)
      if (!Array.isArray(sessions) || sessions.length > 100) throw new VaultError()
      const seen = new Set<string>()
      return sessions.map((s: unknown) => {
        if (!record(s) || !objectID(s.id) || seen.has(s.id) || (s.kind !== 'human' && s.kind !== 'app') ||
          typeof s.principal !== 'string' || !s.principal || !timestamp(s.expiresAt) || typeof s.blocked !== 'boolean') throw new VaultError()
        seen.add(s.id)
        return {id:s.id, kind:s.kind, principal:s.principal, expiresAt:s.expiresAt, blocked:s.blocked}
      })
    },
    revokeSession: async (info: Overview, id: string) => {
      if (!adminProof(info)) throw new VaultError(403)
      if (!objectID(id)) throw new VaultError(422)
      const result = await call(`/sessions/${id}/revoke`, 'POST', {}, undefined, 200)
      if (result.id !== id) throw new VaultError()
    },
    previewApp: async (info: Overview, list: AppList, paths: string[], draft: AppDraft): Promise<string> => {
      if (!adminProof(info) || !appCreateAllowed(info,list)) throw new VaultError(403)
      if (!validAppDraft(draft,list,paths)) throw new VaultError(422)
      const {policy} = await call('/approles/preview','POST',appInput(draft),undefined,200)
      if (typeof policy !== 'string' || !policy.length) throw new VaultError()
      return policy
    },
    // The answer is the only copy. A lost one ends by itself and is listed under the native sessions.
    cliToken: async (info: Overview, write: boolean): Promise<CLIToken> => {
      if (info.state !== 'ready' || !info.connection || info.pid !== target.pid || info.serviceId !== target.serviceId || info.location !== target.location || (write && !info.canWrite)) throw new VaultError(403)
      const r = await call('/token', 'POST', write ? {write: true} : {}, undefined, 200)
      if (typeof r.token !== 'string' || r.token.length > 8192 || !/^[!-~]+$/.test(r.token) || r.namespace !== info.connection.namespace ||
        !timestamp(r.expiresAt) || typeof r.write !== 'boolean' || (r.write && !write)) throw new VaultError()
      return {token: r.token, expiresAt: r.expiresAt, write: r.write}
    },
    createApp: async (info: Overview, list: AppList, paths: string[], draft: AppDraft): Promise<AppCredential | AppLogin> => {
      if (!adminProof(info) || !appCreateAllowed(info,list)) throw new VaultError(403)
      if (!validAppDraft(draft,list,paths)) throw new VaultError(422)
      const fresh = await apps(info)
      if (!appCreateAllowed(info,fresh) || !validAppDraft(draft,fresh,paths)) throw new VaultError(409)
      const {name, path, kubernetes} = draft
      const r = await call('/approles','POST',appInput(draft),undefined,200)
      if (kubernetes) {
        const login = loginMetadata(r), k = login.kubernetes
        if (login.name !== name || login.path !== path || login.state !== 'active' || k?.clusterId !== kubernetes.clusterId ||
          k.namespace !== kubernetes.namespace || k.serviceAccount !== kubernetes.serviceAccount) throw new VaultError()
        if (record(r.kubernetes) && typeof r.kubernetes.esoYaml === 'string') k.esoYaml = r.kubernetes.esoYaml
        return login
      }
      return issued(r)
    },
    replaceApp: async (info: Overview, login: AppLogin, overlapHours: number): Promise<AppCredential> => {
      if (!adminProof(info) || login.canReplace !== true) throw new VaultError(403)
      if (!objectID(login.id) || !validOverlap(overlapHours)) throw new VaultError(422)
      const r = await call(`/approles/${login.id}/replace`,'POST',{overlapHours},undefined,200)
      if (r.id === login.id || !timestamp(r.previousExpiresAt)) throw new VaultError()
      return {...issued(r), previousExpiresAt:r.previousExpiresAt}
    },
    revokeApp: async (info: Overview, login: AppLogin) => {
      if (!adminProof(info)) throw new VaultError(403)
      if (!objectID(login.id) || login.state === 'revoked') throw new VaultError(422)
      const result = loginMetadata(await call(`/approles/${login.id}/revoke`,'POST',{},undefined,200))
      if (result.id !== login.id || result.path !== login.path || result.name !== login.name || result.state !== 'revoked') throw new VaultError()
    },
    enable: async (proof: Overview) => {
      if (!enableOffered(proof, target)) throw new VaultError(403)
      // The user may have left the confirmation open. Recheck this exact target; never follow it elsewhere.
      const fresh = overview(await call(), target)
      if (!enableOffered(fresh, target)) throw new VaultError(409)
      const result = overview(await call('/enable', 'POST', {}, undefined, 200), target)
      if (result.state !== 'ready') throw new VaultError()
      return result
    },
    // Counts for a Vault that holds or may hold something; none to detach one that was never enabled.
    remove: async (proof: Overview, projectName: string) => {
      if (proof.canRemove !== true || proof.pid !== target.pid || proof.serviceId !== target.serviceId || proof.location !== target.location) throw new VaultError(403)
      if (!projectName) throw new VaultError(422)
      const unused = proof.state === 'disabled'
      const result = await call('/remove', 'POST', {confirm: projectName, ...(unused ? {} : {secretCount: proof.secretCount, keyCount: proof.keyCount})}, undefined, 200)
      if (result.serviceId !== target.serviceId || result.location !== target.location || result.state !== (unused ? 'detached' : 'removing')) throw new VaultError()
    },
    review: async (info: Overview): Promise<Review> => {
      if (!reviewProof(info)) throw new VaultError(403)
      const r = await call('/review', 'GET', undefined, undefined, 200)
      if (typeof r.usable !== 'boolean' || !digestOK(r.digest) || !Array.isArray(r.members)) throw new VaultError()
      const members = r.members.map((m: unknown) => {
        if (!record(m) || typeof m.id !== 'string' || !m.id || typeof m.name !== 'string' || !m.name || typeof m.canRead !== 'boolean' ||
          typeof m.canWrite !== 'boolean' || typeof m.canAdmin !== 'boolean') throw new VaultError()
        return {id: m.id, name: m.name, canRead: m.canRead, canWrite: m.canWrite, canAdmin: m.canAdmin}
      })
      return {usable: r.usable, digest: r.digest, members, endedLogins: names(r.endedLogins, segment),
        lostSecrets: names(r.lostSecrets, validPath), changedSecrets: changes(r.changedSecrets, validPath), unknownSecrets: names(r.unknownSecrets, validPath),
        lostKeys: names(r.lostKeys, segment), changedKeys: changes(r.changedKeys, segment), unknownKeys: names(r.unknownKeys, segment)}
    },
    // The digest binds the confirmation to the lists that were shown.
    confirmReview: async (info: Overview, review: Review, projectName: string) => {
      if (!reviewProof(info) || !review.usable) throw new VaultError(403)
      if (!projectName) throw new VaultError(422)
      const result = await call('/review', 'POST', {confirm: projectName, digest: review.digest}, undefined, 200)
      if (result.state !== 'ready') throw new VaultError()
    },
    release: async (info: Overview, kind: 'path' | 'key', name: string) => {
      if (!adminProof(info)) throw new VaultError(403)
      if (!(kind === 'path' ? validPath(name) : segment(name))) invalid()
      const result = await call('/quarantine/release', 'POST', {[kind]: name, confirmation: name}, undefined, 200)
      if (!positive(result.version)) throw new VaultError()
    },
    secrets, keyring,
    paths: async () => (await secrets()).paths,
    history: async (path: string): Promise<History> => {
      const {versions, currentVersion, itemId} = await call('/versions', 'GET', undefined, path)
      if (!positive(currentVersion) || !Array.isArray(versions) || !versions.every(validVersion) || (itemId !== undefined && !objectID(itemId))) throw new VaultError()
      return { currentVersion, itemId, versions: versions.map(({version, deleted, destroyed}) => ({version, deleted, destroyed})).sort((a,b) => b.version-a.version) }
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
    destroy: async (path: string, itemId: string, version: number, confirmation: string) => {
      if (!validPath(path) || !objectID(itemId) || !positive(version) || confirmation !== `${path} ${version}`) invalid()
      const result = await call('/destroy', 'POST', {path, itemId, version, confirmation})
      if (result.version !== version) throw new VaultError()
    },
    forget: async (path: string, itemId: string, confirmation: string) => {
      if (!validPath(path) || !objectID(itemId) || confirmation !== path) invalid()
      const result = await call('/forget', 'POST', {path, itemId, confirmation})
      if (result.forgotten !== true) throw new VaultError()
    },
    keys: async () => (await keyring()).keys,
    createKey: async (name: string) => { if (!newKeyName(name)) invalid(); const r = await call('/keys', 'POST', {name}); if (!validKey(r) || r.name !== name) throw new VaultError() },
    rotate: async (key: Key) => { if (!validKey(key)) invalid(); const r = await call(`/keys/${key.name}/rotate`, 'POST', {expectedVersion: key.latestVersion});
      if (!validKey(r) || r.name !== key.name || r.latestVersion <= key.latestVersion) throw new VaultError() },
    configureKey: async (info: Overview, key: Key, minDecryptionVersion: number) => {
      if (!adminProof(info)) throw new VaultError(403)
      if (!validKey(key) || !positive(minDecryptionVersion) || minDecryptionVersion > key.latestVersion) invalid()
      const r = await call(`/keys/${key.name}/config`, 'POST', {expectedVersion: key.latestVersion, minDecryptionVersion}, undefined, 200)
      if (!validKey(r) || r.name !== key.name || r.latestVersion !== key.latestVersion || r.minDecryptionVersion !== minDecryptionVersion) throw new VaultError()
    },
    deleteKey: async (info: Overview, key: Key, confirm: string) => {
      if (!adminProof(info)) throw new VaultError(403)
      if (!validKey(key) || confirm !== key.name) invalid()
      const r = await call(`/keys/${key.name}/delete`, 'POST', {expectedVersion: key.latestVersion, confirm}, undefined, 200)
      if (r.name !== key.name || r.deleted !== true) throw new VaultError()
    },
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
