// One-click apps. prj-aurora is offered two apps, and a third that no location can take; it has the wiki. Every other project
// is offered none. A run goes one step on at each read of the app.
//   __mockCloudEnding   the site gives names that end in this
//   __mockAppVersion    the version the release has of each app. From 2.0.0 on the wiki also asks for its owner
//   __mockApps          "none": nothing is offered any more, "gone": and the project has no app either
//   __mockRecordsRight  the records the customer has to add are there now (handlers/certificates.ts)
//   __mockAppStorage    the storage that the check answers for every server, null: only the placement decides it
//   __mockAppBodies     what the page sent with each check, create, action and reveal
// The image needs a disk of 12 GiB, whatever the app says, and every flavor but the smallest is on the fast storage.
// Names below example.org are in a zone of the project, and something stands at taken.example.org already; any other domain needs
// its records from the customer. An install at fails.example.org stops, and a delete waits for DNS once at slow.example.org.
import { ApiError } from "@/lib/api"
import type { CloudResource } from "@/lib/types"
import type { App, AppField, AppOffer, AppProblem, AppRead, AppSize } from "@/pages/platform/apps/apps"
import type { TodoItem } from "@/pages/network/certificates"
import { on } from "../router"
import { db } from "../db"

type Hooks = { __mockCloudEnding?: string; __mockAppVersion?: string; __mockApps?: "none" | "gone"; __mockRecordsRight?: boolean; __mockAppStorage?: AppSize["storage"]; __mockAppBodies?: { call: string; body: unknown }[] }
const hooks = () => globalThis as Hooks
const sent = (call: string, body: unknown) => void (hooks().__mockAppBodies ??= []).push({ call, body: structuredClone(body) })

const version = () => hooks().__mockAppVersion ?? "1.0.0"
const ready = [{ serviceId: "svc-proxmox-1", ready: true, why: "" }]
const host: AppField = { key: "hostname", type: "hostname", label: "Site address", help: "Enter a host name such as www.example.org, without https:// or a path.", required: true }
const owner: AppField = { key: "owner", type: "text", label: "Owner", required: true }
const offers = (v = version()): AppOffer[] => [
  {
    name: "web-server", version: version(), title: "Web server with HTTPS", summary: "Serve a static site with nginx on Debian 13 and redirect HTTP to HTTPS.", stability: "preview",
    form: [host], roles: [{ name: "server", public: true, certificate: true, size: { vcpu: 1, memoryMiB: 1024, diskGiB: 10 } }], cloudNameField: "hostname", locations: ready,
  },
  {
    name: "wiki", version: version(), title: "Team wiki", summary: "Pages that a team writes together.", stability: "stable",
    icon: btoa('<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><path fill="#ff5c00" d="M3 4h18v3l-4 13h-3l-2-8-2 8H7L3 7z"/></svg>'),
    form: [
      host,
      { key: "contact", type: "email", label: "Contact address", default: "admin@${form.hostname}" },
      { key: "signup", type: "choice", label: "Who can join", options: ["nobody", "with a code"], default: "nobody" },
      { key: "code", type: "secret", label: "Code to join", required: true, showIf: { key: "signup", equals: "with a code" } },
      { key: "importToken", type: "secret", label: "Import token", help: "Reads the pages of your old wiki once.", once: true },
      { key: "language", type: "text", label: "Language", default: "en", fixed: true },
      { key: "compact", type: "boolean", label: "Compact pages", default: false },
      { key: "remark", type: "note", label: "The first start takes a few minutes." },
      ...(v >= "2" ? [owner] : []),
    ],
    roles: [{ name: "server", public: true, certificate: true, size: { vcpu: 1, memoryMiB: 2048, diskGiB: 20 } }], cloudNameField: "hostname", locations: ready,
  },
  {
    name: "file-store", version: version(), title: "File store", summary: "Share files with your team.", stability: "preview", form: [host],
    roles: [{ name: "server", public: true, certificate: true, size: { vcpu: 2, memoryMiB: 2048, diskGiB: 40 } }], cloudNameField: "", locations: [{ serviceId: "svc-proxmox-1", ready: false, why: "Missing image: debian-13" }],
  },
]
const offered = (pid: string) => (pid === "prj-aurora" && !hooks().__mockApps ? offers() : [])
const offerOf = (name: unknown, v?: string) => offers(v).find((o) => o.name === name)!
// What a create would order.
const IMAGE_GIB = 12
const sizesOf = (data: Record<string, any>): AppSize[] => (offerOf(data.app)?.roles ?? []).map((r) => {
  const { flavorId = "flv-small", diskGiB = 0 } = data.roles?.[r.name] ?? {}
  const minDiskGiB = Math.max(r.size.diskGiB, IMAGE_GIB)
  return { name: r.name, flavorId, diskGiB: Math.max(diskGiB, minDiskGiB), minDiskGiB, storage: hooks().__mockAppStorage !== undefined ? hooks().__mockAppStorage! : { profile: flavorId === "flv-small" ? "standard" : "high-iops", class: "" } }
})

// What an app keeps next to its row, as the API does: nothing of it is in the list.
type Kept = { once: string[]; todo: TodoItem[]; replace: Record<string, string[]>; log: string; held?: boolean }
const kept = new Map<string, Kept>()
const keep = (app: App & { id?: string }) => {
  const key = app.id ?? ""
  if (!kept.has(key)) kept.set(key, { once: [], todo: [], replace: {}, log: "" })
  return kept.get(key)!
}

const wikiServer = db.cloud.find((r) => r.name === "team-wiki-server")!
const wiki: CloudResource = {
  id: "res-app-001", externalId: "app-0a1b2c3d4e5f", type: "APP", projectId: "prj-aurora", serviceId: "svc-proxmox-1", region: "RegionOne", createdAt: "2026-06-20T09:30:00Z",
  data: { app: {
    id: "0a1b2c3d4e5f", name: "team-wiki", app: "wiki", version: "1.0.0", title: "Team wiki", status: "RUNNING", step: "", message: "", installed: true, cloudName: "",
    values: { hostname: "wiki.example.org", contact: "admin@wiki.example.org", signup: "nobody", language: "en", compact: false },
    roles: [{ name: "server", flavorId: "m1.small", diskGiB: 20, serverRowId: wikiServer.id, privateIp: "10.0.0.51", publicIp: "203.0.113.51" }],
  } },
}
if (hooks().__mockApps === "gone") db.cloud = db.cloud.filter((r) => r !== wikiServer)
else db.cloud.push(wiki)

const nameOf = (app: App) => app.cloudName || String(app.values?.hostname ?? "")

// The record and the certificate of a host name.
function itemsOf(name: string, address: string, replace: Record<string, string[]> = {}): TodoItem[] {
  if (!name) return []
  const ours = name.endsWith(".example.org")
  const values = [{ label: "Name", value: name }, { label: "Type", value: "A" }, { label: "Value", value: address }]
  const taken = name === "taken.example.org" && !replace["dns-a"]
  const record: TodoItem = { id: "dns-a", kind: "dns", required: true, title: `A record ${name}`, state: taken ? "CONFLICT" : ours || hooks().__mockRecordsRight ? "READY" : "WAITING", values }
  if (taken) return [{ ...record, message: "Something else stands at this name", values: [...values, { label: "There now", value: "198.51.100.7" }], replace: ["198.51.100.7"] }]
  if (record.state !== "WAITING") return [record]
  return [
    { id: "cert-cname", kind: "cname", required: true, title: `Add one CNAME record for ${name}, once`, state: "WAITING", message: "It is for the certificate alone.",
      values: [{ label: "Name", value: `_acme-challenge.${name}` }, { label: "Type", value: "CNAME" }, { label: "Value", value: "a1b2c3.acme.example.com" }] },
    { ...record, message: "Add this record where the domain is served. The portal looks for it every few minutes" },
  ]
}

function problemsIn(data: Record<string, any>): AppProblem[] {
  const out: AppProblem[] = []
  const values = data.values ?? {}
  if (data.name === "") out.push({ field: "name", message: "Enter a name" })
  if (!data.cloudName) {
    if (!values.hostname) out.push({ field: "hostname", message: "This field is required" })
    else if (!/^[a-z0-9-]+(\.[a-z0-9-]+)+$/.test(values.hostname)) out.push({ field: "hostname", message: "Enter a domain name below a public suffix, without a wildcard" })
  }
  if (values.signup === "with a code" && !values.code) out.push({ field: "code", message: "This field is required" })
  for (const s of sizesOf(data)) {
    const disk = data.roles?.[s.name]?.diskGiB
    if (disk !== undefined && disk < s.minDiskGiB) out.push({ field: `roles.${s.name}.diskGiB`, message: `Choose a valid disk size of at least ${s.minDiskGiB} GiB.` })
  }
  return out
}
const refuse = (problems: AppProblem[]) => { if (problems.length) throw new ApiError(400, 400, "Check the app settings.", { problems }) }

// The form values that are no secret: what the row holds.
function publicValues(app: string, values: Record<string, unknown>) {
  const form = offerOf(app).form ?? []
  return Object.fromEntries(form.flatMap((f) => {
    if (f.type === "secret" || f.type === "note") return []
    const v = values[f.key] ?? String(f.default ?? "").replace("${form.hostname}", String(values.hostname ?? ""))
    return [[f.key, v]]
  }))
}

export function makeApp(data: Record<string, any>): { app: App } {
  sent("create", data)
  refuse(problemsIn(data))
  const offer = offerOf(data.app)
  const cloudName = data.cloudName ? `${data.name}-3f9a1c.${hooks().__mockCloudEnding}` : ""
  const app = {
    id: db.nextId("app"), name: data.name, app: offer.name, version: offer.version, title: offer.title, status: "INSTALLING" as const, step: "server", message: "Waiting for the servers.",
    cloudName, installed: false, values: publicValues(offer.name, { ...data.values, ...(cloudName ? { hostname: cloudName } : {}) }),
    roles: sizesOf(data).map((s) => ({ name: s.name, flavorId: s.flavorId, diskGiB: s.diskGiB, serverRowId: "", privateIp: "", publicIp: "" })),
  }
  const k = keep(app)
  k.replace = data.replace ?? {}
  if (data.values?.importToken) k.once = ["importToken"]
  return { app }
}

const STEPS = ["server", "address", "certificate", "apply", "dns"]
const MESSAGES: Record<string, string> = { address: "Checking the public address.", certificate: "Getting the certificate.", apply: "The app is being set up.", dns: "Writing the DNS records." }
// A new row object each time: the page's query cache would read a row changed in place as "nothing changed".
function set(row: CloudResource, change: Partial<App>) {
  const next = { ...row, data: { app: { ...row.data!.app, ...change } } }
  db.cloud = db.cloud.map((r) => (r.id === row.id ? next : r))
  return next
}
function advance(row: CloudResource): CloudResource {
  const app = row.data!.app as App
  if (!["INSTALLING", "UPDATING", "WAITING"].includes(app.status)) return row
  const k = keep(app)
  const name = nameOf(app)
  const items = app.cloudName ? [] : itemsOf(name, app.roles?.[0].publicIp ?? "", k.replace)
  const missing = items.filter((i) => i.state === "WAITING")
  if (app.step === "certificate" && missing.length) {
    k.todo = items
    return set(row, { status: "WAITING", message: "The certificate waits for a DNS record." })
  }
  if (app.step === "apply" && name === "fails.example.org" && !k.log) {
    k.log = "Setting up the app\nE: The package list could not be read\n"
    return set(row, { status: "FAILED", message: "The app could not be set up. Look at the log, then try again." })
  }
  const step = STEPS[STEPS.indexOf(app.step ?? "") + 1]
  const status = app.installed ? "UPDATING" as const : "INSTALLING" as const
  if (step) return set(row, { status, step, message: MESSAGES[step], ...(step === "address" ? { roles: app.roles?.map((r) => ({ ...r, privateIp: "10.0.0.52", publicIp: "203.0.113.52" })) } : {}) })
  k.todo = items.filter((i) => i.state !== "READY")
  return set(row, { status: "RUNNING", step: "", message: "", installed: true })
}

export function actOnApp(row: CloudResource, action: string, data: Record<string, any>) {
  sent(action, data)
  const app = row.data!.app as App
  if (["INSTALLING", "UPDATING", "DELETING"].includes(app.status)) throw new ApiError(409, 409, "The app is being changed. Wait until that has ended.")
  const k = keep(app)
  const change: Partial<App> = { status: app.installed ? "UPDATING" : "INSTALLING", step: "server", message: "Waiting for the servers." }
  if (action === "RETRY") {
    if (!app.installed && k.once.some((key) => !data.values?.[key])) refuse(k.once.map((field) => ({ field, message: "This field is required" })))
    change.step = "apply"
  } else if (action === "SET_VALUES") {
    refuse(problemsIn({ ...data, app: app.app }))
    Object.assign(k.replace, data.replace)
    if (data.cloudName === false) change.cloudName = ""
    change.values = publicValues(app.app, { ...app.values, ...data.values })
  } else if (action === "UPDATE") {
    const form = offerOf(app.app, data.version).form ?? []
    refuse(form.includes(owner) && !data.values?.owner ? [{ field: "owner", message: "This field is required" }] : [])
    change.version = data.version
  } else throw new ApiError(400, 400, `Unknown action ${action}`)
  return set(row, change)
}

export function deleteApp(id: string) {
  const row = db.cloud.find((r) => r.id === id && r.type === "APP")
  if (!row) return
  const app = row.data!.app as App
  const k = keep(app)
  if (nameOf(app) === "slow.example.org" && !k.held) {
    k.held = true
    const message = "The DNS record could not be removed yet. Delete the app again in a few minutes."
    set(row, { status: "DELETING", message })
    throw new ApiError(409, 409, message)
  }
  db.cloud = db.cloud.filter((r) => !app.roles?.some((role) => role.serverRowId === r.id))
}

on("GET /project/:pid/apps", ({ params }) => {
  const apps = offered(params.pid)
  return { data: { apps, cloudEnding: apps.length ? hooks().__mockCloudEnding ?? "" : "" } }
})
on("POST /project/:pid/apps/check", ({ opts }) => {
  const { data } = opts.body as { data: Record<string, any> }
  sent("check", data)
  if (data.version !== version()) throw new ApiError(409, 409, "The app version has changed. Reload the form.")
  const problems = problemsIn(data)
  return { data: { problems, roles: sizesOf(data), items: problems.some((p) => p.field === "hostname") || data.cloudName ? [] : itemsOf(data.values.hostname, "the public address of server") } }
})

const rowOf = (pid: string, id: string) => {
  const row = db.cloud.find((r) => r.id === id && r.type === "APP" && r.projectId === pid)
  if (!row) throw new ApiError(404, 404, "App not found")
  return row
}
const LOGINS = [{ label: "Administrator", user: "admin" }]
on("GET /project/:pid/apps/:id", ({ params }) => {
  const row = advance(rowOf(params.pid, params.id))
  const app = row.data!.app as App
  const k = keep(app)
  const name = nameOf(app)
  const update = (offered(params.pid).length || app.installed) && version() > app.version ? version() : ""
  const installed = offerOf(app.app, app.version)
  const read: AppRead = {
    resource: row, todo: k.todo, links: app.installed ? [{ label: "Your site", url: `https://${name}/` }] : [], logins: app.app === "wiki" ? LOGINS : [],
    notes: app.app === "web-server" ? ["Put your pages in /var/www/site on the server."] : [], update, onceNeeded: k.once,
    form: installed.form ?? [], updateForm: update ? offerOf(app.app).form ?? [] : [], cloudNameField: installed.cloudNameField, cloudEnding: hooks().__mockCloudEnding ?? "",
    elsewhere: app.cloudName || name.endsWith(".example.org") ? [] : [{ name, type: "A", values: ["203.0.113.52"] }],
  }
  return { data: read }
})
on("POST /project/:pid/apps/:id/reveal", ({ params, opts }) => {
  const app = rowOf(params.pid, params.id).data!.app as App
  const { what } = opts.body as { what: string }
  sent("reveal", { what })
  return { data: what === "log" ? { log: keep(app).log } : { logins: LOGINS.map((l) => ({ ...l, password: "mock-wiki-password-1" })) } }
})
