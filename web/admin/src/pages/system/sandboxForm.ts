// sandboxForm.ts — the shape of the form in sandboxProvider.tsx: its empty state, its checks, and what it reads from and
// writes to the stored provider.

export type SandboxFormState = {
  name: string
  status: string
  region: string
  kubeconfig: string
  proxmoxServiceId: string
  // One template per line: `name=image cpu memoryGiB [description…]`
  templates: string
  // The sandbox domain sandbox-proxy serves (<port>-<id>.<domain>): published ports (SB4) and, with envd, the E2B API.
  domain: string
  // envd in every sandbox, which the E2B-compatible API at /e2b needs (with a domain).
  envd: boolean
  maxCpu: string
  maxMemoryGiB: string
  maxTimeoutSeconds: string
  defaultTimeoutSeconds: string
  maxConcurrent: string
  // The per-project default quota (D10); a project's own quota overrides it key by key.
  quotaSandboxes: string
  quotaVcpus: string
  quotaRamMb: string
  quotaGpus: string
  // The sandbox registry (docs/managed-sandbox.md §6): where custom templates go, and whether built-in templates follow
  // the prepull DaemonSet to a new digest.
  templateRegistry: string
  imageAdoption: string
  // Custom template builds and the pruning of their images (docs/managed-sandbox.md §7). Keys are write-only.
  registryCa: string
  registryPrune: string
  registryGcUser: string
  registryGcPassword: string
  registryMirror: string
  buildEndpoint: string
  buildPodEndpoint: string
  buildBucket: string
  buildRegion: string
  buildAccessKey: string
  buildSecretKey: string
  storedSandbox: Record<string, any>
  egressMbps: string
  abuseJSON: string
  rotationJSON: string
  rotationKubeconfig: string
  // config.sandbox.functions: serverless functions on this cluster (internal/cloud/sandbox FunctionsConfig). A number
  // field left empty takes the API's default. The floors are "0" or "1".
  fnEnabled: boolean
  fnMinInstances: string
  fnMaxMinInstances: string
  fnIdleSeconds: string
  fnMinIdleSeconds: string
  fnMaxIdleSeconds: string
  fnMaxCpuMillis: string
  fnMaxMemoryMi: string
  fnMaxInstances: string
  fnMaxFunctions: string
  // config.sandbox.functions.projectQuota: what a project may hold when it has no functionQuota of its own.
  fnQuotaFunctions: string
  fnQuotaVcpus: string
  fnQuotaRamMb: string
  // config.sandbox.functions.public: who may serve functions on the public address. One project id per line.
  fnPublic: boolean
  fnPublicProjects: string
  // config.platformInstallationId: the managed-services installation that built this provider ("" for one added by
  // hand). Functions exist only on a provider whose installation built the function side.
  installationId: string
}

export const emptySandboxForm: SandboxFormState = {
  name: "",
  status: "DISABLED",
  region: "",
  kubeconfig: "",
  proxmoxServiceId: "",
  templates: "",
  domain: "",
  envd: false,
  maxCpu: "",
  maxMemoryGiB: "",
  maxTimeoutSeconds: "",
  defaultTimeoutSeconds: "",
  maxConcurrent: "",
  quotaSandboxes: "",
  quotaVcpus: "",
  quotaRamMb: "",
  quotaGpus: "",
  templateRegistry: "",
  imageAdoption: "off",
  registryCa: "",
  registryPrune: "off",
  registryGcUser: "",
  registryGcPassword: "",
  registryMirror: "",
  buildEndpoint: "",
  buildPodEndpoint: "",
  buildBucket: "",
  buildRegion: "",
  buildAccessKey: "",
  buildSecretKey: "",
  storedSandbox: {},
  egressMbps: "100",
  abuseJSON: '{"action":"alert","cpuPercent":90,"windowSeconds":900,"trafficBytes":65536,"notifyEmails":[]}',
  rotationJSON: '{"enabled":false,"intervalHours":168,"namespace":"pc-sandbox","cluster":"pc-sandbox","machineDeployments":[]}',
  rotationKubeconfig: "",
  fnEnabled: false,
  fnMinInstances: "0",
  fnMaxMinInstances: "0",
  fnIdleSeconds: "",
  fnMinIdleSeconds: "",
  fnMaxIdleSeconds: "",
  fnMaxCpuMillis: "",
  fnMaxMemoryMi: "",
  fnMaxInstances: "",
  fnMaxFunctions: "",
  fnQuotaFunctions: "",
  fnQuotaVcpus: "",
  fnQuotaRamMb: "",
  fnPublic: false,
  fnPublicProjects: "",
  installationId: "",
}

// id: the field of sandboxProvider.tsx that the message is about.
export type SandboxProblem = { id: string; message: string }

export type TemplateOffer = { image: string; cpu: number; memoryGiB: number; description?: string }

function templateLines(templates: Record<string, TemplateOffer>) {
  return Object.entries(templates)
    .map(([name, t]) => `${name}=${t.image} ${t.cpu ?? 1} ${t.memoryGiB ?? 1}${t.description ? " " + t.description : ""}`)
    .join("\n")
}

// Append to the draft, not a re-render of it. Keep startup commands and other fields off the one-line form.
export function withMissingTemplates(form: SandboxFormState, release: Record<string, TemplateOffer>) {
  const current = form.templates.trim() ? parseTemplates(form.templates) : {}
  if (!current) return form
  const missing = Object.fromEntries(Object.entries(release).filter(([name]) => !Object.hasOwn(current, name)))
  if (!Object.keys(missing).length) return form
  const separator = form.templates && !form.templates.endsWith("\n") ? "\n" : ""
  return {
    ...form,
    templates: form.templates + separator + templateLines(missing),
    storedSandbox: { ...form.storedSandbox, templates: { ...form.storedSandbox.templates, ...missing } },
  }
}

// parseTemplates reads `name=image cpu memoryGiB [description…]` lines; null when a line is malformed.
export function parseTemplates(raw: string): Record<string, TemplateOffer> | null {
  const out: Record<string, TemplateOffer> = {}
  for (const line of raw.split("\n").map((l) => l.trim()).filter(Boolean)) {
    const m = /^([a-z0-9][a-z0-9-]*)=(\S+)\s+(\d+)\s+(\d+)(?:\s+(.*))?$/.exec(line)
    if (!m) return null
    out[m[1]] = { image: m[2], cpu: Number(m[3]), memoryGiB: Number(m[4]), ...(m[5] ? { description: m[5] } : {}) }
  }
  return Object.keys(out).length ? out : null
}

const jsonBlock = (s: string) => { try { const v = JSON.parse(s); return v && !Array.isArray(v) && typeof v === "object" ? v : null } catch { return null } }
const num = (s: string) => (s.trim() === "" ? undefined : Number(s))
const okNum = (s: string) => s.trim() === "" || (Number.isInteger(Number(s)) && Number(s) >= 0)

export function automaticActionError(f: SandboxFormState): string | null {
  const action = jsonBlock(f.abuseJSON)?.action
  if (action !== "pause" && action !== "kill") return null
  if (f.envd) return "Pause/kill CPU responses require envd off: silent SDK exec activity cannot be proved. Use alert on E2B providers."
  if (action === "pause" && (!f.templateRegistry.trim() || !f.buildBucket.trim() || !f.buildEndpoint.trim())) return "Automatic pause needs a template registry and build bucket, but managed saved lifecycle is currently held; configure alert instead."
  return null
}

type FnKey = "fnIdleSeconds" | "fnMinIdleSeconds" | "fnMaxIdleSeconds" | "fnMaxCpuMillis" | "fnMaxMemoryMi" | "fnMaxInstances" | "fnMaxFunctions"
// The number fields of the functions block: form key, key in the block, label, the API's default (WithDefaults, also
// what 0 means), the lowest and the highest value FunctionsConfig.Validate takes.
export const FN_NUMBERS: Array<[FnKey, string, string, number, number, number?]> = [
  ["fnIdleSeconds", "idleSeconds", "Default idle time (s)", 300, 1],
  ["fnMinIdleSeconds", "minIdleSeconds", "Shortest idle time a function may set (s)", 60, 60],
  ["fnMaxIdleSeconds", "maxIdleSeconds", "Longest idle time a function may set (s)", 3600, 1],
  ["fnMaxCpuMillis", "maxCpuMillis", "Max CPU per instance (millicores)", 2000, 250],
  ["fnMaxMemoryMi", "maxMemoryMi", "Max memory per instance (Mi)", 4096, 256],
  ["fnMaxInstances", "maxInstances", "Most instances a function may scale to", 5, 1, 100],
  ["fnMaxFunctions", "maxFunctions", "Functions per project, whatever its quota", 20, 1],
]
type FnQuotaKey = "fnQuotaFunctions" | "fnQuotaVcpus" | "fnQuotaRamMb"
export const FN_QUOTA: Array<[FnQuotaKey, string, string, number]> = [
  ["fnQuotaFunctions", "functions", "Functions", 20],
  ["fnQuotaVcpus", "vcpus", "vCPU", 8],
  ["fnQuotaRamMb", "ramMb", "RAM (MB)", 16384],
]
// Each label of the domain as sandbox.validName takes it: functions are served at <name>-<6 hex>.<sandbox domain>.
const DNS_NAME = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$/

const projectIds = (f: SandboxFormState) => f.fnPublicProjects.split(/[\s,]+/).filter(Boolean)

// functionsProblem mirrors FunctionsConfig.Validate and Config.ValidateFunctions (internal/cloud/sandbox/config.go):
// the first reason the block would make functions unavailable, or null. The API does not check a block that is off, so
// neither does this, beyond every number being a number.
function functionsProblem(f: SandboxFormState): SandboxProblem | null {
  for (const [k, key, label] of FN_NUMBERS) if (!okNum(f[k])) return { id: `sb-fn-${key}`, message: `${label}: a whole number, or empty for the default.` }
  for (const [k, key, label] of FN_QUOTA) if (!okNum(f[k])) return { id: `sb-fn-q-${key}`, message: `${label}: a whole number, or empty for the default.` }
  if (projectIds(f).some((id) => id === "*" || id.toLowerCase() === "all")) return { id: "sb-fn-public-projects", message: "Public access: name the projects by id, one by one. There is no entry for every project." }
  if (!f.fnEnabled) return null
  if (!DNS_NAME.test(f.domain.trim())) return { id: "sb-domain", message: "Functions need the sandbox domain: every function is served at <name>-<6 hex>.<sandbox domain>." }
  const v = Object.fromEntries(FN_NUMBERS.map(([k, , , def]) => [k, num(f[k]) || def])) as Record<FnKey, number>
  for (const [k, key, label, , low, high] of FN_NUMBERS) {
    if (v[k] < low) return { id: `sb-fn-${key}`, message: `${label}: at least ${low}.` }
    if (high !== undefined && v[k] > high) return { id: `sb-fn-${key}`, message: `${label}: at most ${high}.` }
  }
  if (v.fnIdleSeconds < v.fnMinIdleSeconds || v.fnIdleSeconds > v.fnMaxIdleSeconds) return { id: "sb-fn-idleSeconds", message: "The default idle time must be between the shortest and the longest idle time." }
  return null
}

export const functionsFormError = (f: SandboxFormState) => functionsProblem(f)?.message ?? ""

// functionsBlock is config.sandbox.functions as the form holds it, over what is stored (keys the form does not show
// stay). undefined when nothing is stored and the form was not touched: the body is then the one of a release without
// functions.
function functionsBlock(f: SandboxFormState): Record<string, any> | undefined {
  const stored = f.storedSandbox.functions as Record<string, any> | undefined
  const fields = [...FN_NUMBERS, ...FN_QUOTA].map(([k]) => f[k])
  if (!stored && !f.fnEnabled && f.fnMinInstances === "0" && f.fnMaxMinInstances === "0" && fields.every((x) => x.trim() === "")) return undefined
  const block: Record<string, any> = { ...stored, enabled: f.fnEnabled, minInstances: Number(f.fnMinInstances), maxMinInstances: Number(f.fnMaxMinInstances) }
  for (const [k, key] of FN_NUMBERS) {
    if (num(f[k]) === undefined) delete block[key] // empty: the API's default
    else block[key] = num(f[k])
  }
  const quota = compact(Object.fromEntries(FN_QUOTA.map(([k, key]) => [key, num(f[k])])))
  if (Object.keys(quota).length) block.projectQuota = quota
  else delete block.projectQuota
  // Written only when the form changed it, over the stored block: its rate limit stays.
  if (f.fnPublic !== (stored?.public?.enabled === true) || f.fnPublicProjects !== (stored?.public?.allowedProjects ?? []).join("\n"))
    block.public = { ...stored?.public, enabled: f.fnPublic, allowedProjects: projectIds(f) }
  return block
}

// The first thing that keeps the form from being saved, from the top of the page down: the field and what to enter there.
export function sandboxFormProblem(f: SandboxFormState, requireKubeconfig = true): SandboxProblem | null {
  const action = automaticActionError(f)
  const checks: Array<[ok: boolean, id: string, message: string]> = [
    [!!f.name.trim(), "sb-name", "Name: enter a name."],
    [!!f.region.trim(), "sb-region", "Region: enter a region."],
    [!!f.proxmoxServiceId.trim(), "sb-pve", "Proxmox provider of the workers: choose one."],
    [okNum(f.egressMbps), "sb-egress", "Default egress cap: enter a whole number, 0 or more."],
    [jsonBlock(f.abuseJSON) !== null, "sb-abuse", "Sustained CPU policy: this is not a JSON object."],
    [action === null, "sb-abuse", `Sustained CPU policy: ${action}`],
    [jsonBlock(f.rotationJSON) !== null, "sb-rotation", "Worker rotation: this is not a JSON object."],
    [!requireKubeconfig || !!f.kubeconfig.trim(), "sb-kubeconfig", "Kubeconfig: paste the kubeconfig of the sandbox cluster."],
    [parseTemplates(f.templates) !== null, "sb-templates", "Templates: enter at least one, each line as name=image cpu memoryGiB description."],
    ...LIMITS.map(([k, id, label]): [boolean, string, string] => [okNum(f[k]), id, `${label}: enter a whole number, 0 or more, or leave it empty.`]),
  ]
  const bad = checks.find(([ok]) => !ok)
  return bad ? { id: bad[1], message: bad[2] } : functionsProblem(f)
}

const LIMITS = [
  ["maxCpu", "sb-maxcpu", "Max vCPU per sandbox"],
  ["maxMemoryGiB", "sb-maxmem", "Max GiB per sandbox"],
  ["maxConcurrent", "sb-maxconc", "Max at once"],
  ["maxTimeoutSeconds", "sb-maxto", "Max time limit"],
  ["defaultTimeoutSeconds", "sb-defto", "Default time limit"],
  ["quotaSandboxes", "sb-qn", "Default project quota, sandboxes"],
  ["quotaVcpus", "sb-qc", "Default project quota, vCPU"],
  ["quotaRamMb", "sb-qr", "Default project quota, RAM"],
  ["quotaGpus", "sb-qg", "Default project quota, GPUs"],
] as const

export const sandboxFormValid = (f: SandboxFormState, requireKubeconfig = true) => sandboxFormProblem(f, requireKubeconfig) === null

function compact(o: Record<string, number | undefined>) {
  return Object.fromEntries(Object.entries(o).filter(([, v]) => v !== undefined))
}

// mergeTemplates keeps what the one-line form cannot show (startCmd, readyCmd, user, workdir, startAsRoot, gpu) on a
// template still listed under the same name, so editing the list never strips code-interpreter's start command.
function mergeTemplates(stored: Record<string, any> | undefined, parsed: Record<string, TemplateOffer>) {
  const out: Record<string, any> = {}
  for (const [name, t] of Object.entries(parsed)) {
    const old = stored?.[name]
    // An untouched offer may omit CPU or memory, or have spaces at the ends of its description.
    if (old && old.image === t.image && Number(old.cpu ?? 1) === t.cpu && Number(old.memoryGiB ?? 1) === t.memoryGiB &&
      (String(old.description ?? "").trim() || undefined) === t.description) {
      out[name] = old
      continue
    }
    const { description: _drop, ...keep } = (old ?? {}) as Record<string, any>
    out[name] = { ...keep, ...t }
  }
  return out
}

export function sandboxConfigBlocks(f: SandboxFormState) {
  const region = f.region.trim()
  const domain = f.domain.trim()
  return {
    provider: "sandbox",
    region,
    regions: { [region]: {} },
    services: { sandbox: { [region]: true } },
    sandbox: {
      ...f.storedSandbox,
      egressMbps: num(f.egressMbps),
      abuse: jsonBlock(f.abuseJSON),
      rotation: jsonBlock(f.rotationJSON),
      proxmoxServiceId: f.proxmoxServiceId.trim(),
      templates: mergeTemplates(f.storedSandbox.templates, parseTemplates(f.templates) ?? {}),
      envd: f.envd,
      domain,
      templateRegistry: f.templateRegistry.trim(),
      imageAdoption: f.imageAdoption === "off" ? "" : f.imageAdoption,
      registryCa: f.registryCa.trim(),
      registryPrune: f.registryPrune === "off" ? "" : f.registryPrune,
      buildStorage: f.buildBucket.trim()
        ? { endpoint: f.buildEndpoint.trim(), podEndpoint: f.buildPodEndpoint.trim(), bucket: f.buildBucket.trim(), region: f.buildRegion.trim() }
        : {},
      limits: compact({
        maxCpu: num(f.maxCpu),
        maxMemoryGiB: num(f.maxMemoryGiB),
        maxTimeoutSeconds: num(f.maxTimeoutSeconds),
        defaultTimeoutSeconds: num(f.defaultTimeoutSeconds),
        maxConcurrent: num(f.maxConcurrent),
      }),
      projectQuota: compact({
        sandboxes: num(f.quotaSandboxes),
        sandboxVcpus: num(f.quotaVcpus),
        sandboxRamMb: num(f.quotaRamMb),
        sandboxGpus: num(f.quotaGpus),
      }),
      ...(functionsBlock(f) ? { functions: functionsBlock(f) } : {}),
    },
  }
}

export function hasNewRegistryHost(f: SandboxFormState) {
  const host = f.templateRegistry.trim().split("/")[0]
  return !!host && host !== String(f.storedSandbox.templateRegistry ?? "").split("/")[0]
}

// sandboxSecret is what the form has for the secret: only filled fields, since the API merges non-blank values into the
// stored secret and a blank field means "unchanged".
export function sandboxSecret(f: SandboxFormState): Record<string, string> {
  const all: Record<string, string> = {
    kubeconfig: f.kubeconfig.trim(),
    rotationKubeconfig: f.rotationKubeconfig.trim(),
    registryGcUser: f.registryGcUser.trim(),
    registryGcPassword: f.registryGcPassword,
    registryMirror: hasNewRegistryHost(f) ? f.registryMirror : "",
    buildStorageAccessKey: f.buildAccessKey.trim(),
    buildStorageSecretKey: f.buildSecretKey,
  }
  return Object.fromEntries(Object.entries(all).filter(([, v]) => v !== ""))
}

export function sandboxFormToBody(f: SandboxFormState) {
  return {
    name: f.name.trim(),
    type: "CLOUD",
    status: f.status,
    config: sandboxConfigBlocks(f),
    secret: sandboxSecret(f),
  }
}

export function sandboxFormFromService(svc: { name?: string; status?: string; config?: Record<string, any> }): SandboxFormState {
  const c = svc.config ?? {}
  const sb = (c.sandbox ?? {}) as Record<string, any>
  const l = (sb.limits ?? {}) as Record<string, any>
  const q = (sb.projectQuota ?? {}) as Record<string, any>
  const fn = (sb.functions ?? {}) as Record<string, any>
  const s = (v: unknown) => (v === undefined || v === null ? "" : String(v))
  const templates = templateLines(sb.templates ?? {})
  return {
    ...emptySandboxForm,
    name: svc.name ?? "",
    status: svc.status ?? "DISABLED",
    region: s(c.region),
    proxmoxServiceId: s(sb.proxmoxServiceId),
    templates,
    domain: s(sb.domain),
    envd: sb.envd === true,
    maxCpu: s(l.maxCpu),
    maxMemoryGiB: s(l.maxMemoryGiB),
    maxTimeoutSeconds: s(l.maxTimeoutSeconds),
    defaultTimeoutSeconds: s(l.defaultTimeoutSeconds),
    maxConcurrent: s(l.maxConcurrent),
    quotaSandboxes: s(q.sandboxes),
    quotaVcpus: s(q.sandboxVcpus),
    quotaRamMb: s(q.sandboxRamMb),
    quotaGpus: s(q.sandboxGpus),
    templateRegistry: s(sb.templateRegistry),
    imageAdoption: s(sb.imageAdoption) || "off",
    registryCa: s(sb.registryCa),
    registryPrune: s(sb.registryPrune) === "dry-run" ? "dry-run" : "off", // a stored "on" deletes nothing either
    buildEndpoint: s(sb.buildStorage?.endpoint),
    buildPodEndpoint: s(sb.buildStorage?.podEndpoint),
    buildBucket: s(sb.buildStorage?.bucket),
    buildRegion: s(sb.buildStorage?.region),
    storedSandbox: sb,
    egressMbps: s(sb.egressMbps) || "100",
    abuseJSON: JSON.stringify(sb.abuse ?? JSON.parse(emptySandboxForm.abuseJSON), null, 2),
    rotationJSON: JSON.stringify(sb.rotation ?? JSON.parse(emptySandboxForm.rotationJSON), null, 2),
    fnEnabled: fn.enabled === true,
    fnMinInstances: fn.minInstances === 1 ? "1" : "0",
    fnMaxMinInstances: fn.maxMinInstances === 1 ? "1" : "0",
    ...(Object.fromEntries(FN_NUMBERS.map(([k, key]) => [k, s(fn[key])])) as Record<FnKey, string>),
    ...(Object.fromEntries(FN_QUOTA.map(([k, key]) => [k, s(fn.projectQuota?.[key])])) as Record<FnQuotaKey, string>),
    fnPublic: fn.public?.enabled === true,
    fnPublicProjects: (fn.public?.allowedProjects ?? []).join("\n"),
    installationId: s(c.platformInstallationId),
  }
}
