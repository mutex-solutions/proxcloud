// Apps (docs/api.md, "Project apps"): what the site offers, what the project has installed, and the values of an app's form.
import { useCallback, useEffect, useRef, useState } from "react"
import { useQuery } from "@tanstack/react-query"
import { ApiError, apiFetch } from "@/lib/api"
import { retry } from "@/lib/baremetal"
import { useCloudRight, useUIMenu } from "@/lib/hooks"
import type { CloudResource } from "@/lib/types"
import { orWhenOlder, type TodoItem } from "@/pages/network/certificates"

export type AppField = {
  key: string; label: string; help?: string; default?: unknown; required?: boolean
  type: "text" | "secret" | "number" | "boolean" | "choice" | "email" | "emails" | "domain" | "hostname" | "url" | "cidr" | "note"
  fixed?: boolean // not changed after the install
  once?: boolean // a secret the portal forgets after use
  options?: string[]
  showIf?: { key: string; equals: unknown }
}
export type AppOffer = {
  name: string; version: string; title: string; summary: string; stability: "preview" | "stable"
  icon?: string // an SVG in base64, only for <img>
  form?: AppField[] | null
  roles: { name: string; public: boolean; certificate: boolean; size: { vcpu: number; memoryMiB: number; diskGiB: number } }[]
  cloudNameField: string // "": no name of this cloud for this app
  locations: { serviceId: string; ready: boolean; why: string }[]
}
export type AppOffers = { apps: AppOffer[]; cloudEnding: string }
export type AppStatus = "INSTALLING" | "WAITING" | "RUNNING" | "UPDATING" | "FAILED" | "DELETING"
export type App = {
  name: string; app: string; version: string; title: string; status: AppStatus; step?: string; message?: string
  cloudName?: string; values?: Record<string, unknown> | null; installed?: boolean
  roles?: { name: string; flavorId: string; diskGiB: number; serverRowId?: string; privateIp?: string; publicIp?: string }[] | null
}
export type AppLogin = { label: string; user: string; password?: string }
export type AppRead = {
  resource: CloudResource; todo: TodoItem[]; links: { label: string; url: string }[]; notes: string[]; logins: AppLogin[]
  update: string // "": none
  elsewhere?: { name: string; type: string; values: string[] }[] | null // records only the customer can remove
  onceNeeded: string[]
  form: AppField[] // of the installed version, also when the app is not offered any more
  updateForm: AppField[] // of the version in update
  cloudNameField: string
  cloudEnding: string
}
// What the API would order for a role. storage: what the disk is billed as, null while only the placement can decide it.
export type AppSize = { name: string; flavorId: string; diskGiB: number; minDiskGiB: number; storage: { profile: string; class: string } | null }
export type AppProblem = { field: string; message: string }

// The control of an app's own field has this id and its key. The ones every app has are app-<field>.
export const FIELD = "app-field-"

export const MANAGE = "project:cloud_resource:manage"
export const API_ACCESS = "project:cloud_resource:api_access"

// useCloudRight, but undefined until /init has answered: a page says that a right is missing only when it knows.
export function useAppRight(pid: string, right: "manage" | "api_access"): boolean | undefined {
  const may = useCloudRight(pid, right)
  return useUIMenu(pid).isSuccess ? may : undefined
}

export const appOf = (r: CloudResource) => (r.data?.app ?? {}) as App
export const appsKey = (pid: string) => ["apps", pid]
// While a run is at work nothing else is taken. A run that waits for somebody can be replaced with other settings.
export const appBusy = (a: App) => ["INSTALLING", "UPDATING", "DELETING"].includes(a.status)
const appMoves = (a: App) => appBusy(a) || a.status === "WAITING"
export const problemsOf = (e: unknown) => (e instanceof ApiError && (e.details as { problems?: AppProblem[] } | undefined)?.problems) || []

// null: an API from before apps. The menu of every page asks this, so an answer of another form is no offer and no crash.
export function useAppOffers(pid: string) {
  return useQuery({
    queryKey: [...appsKey(pid), "offers"],
    queryFn: () => apiFetch<AppOffers>(`/project/${pid}/apps`).then((d) => (d?.apps ? d : null)).catch(orWhenOlder<AppOffers | null>(null)),
    enabled: !!pid,
    retry,
  })
}

// The apps of the whole project: this list has no location.
export function useAppRows(pid: string, enabled: boolean) {
  return useQuery({
    queryKey: ["cloud", pid, "APP"],
    queryFn: () => apiFetch<CloudResource[]>(`/project/${pid}/resource?type=APP`, { method: "POST" }),
    enabled: !!pid && enabled,
    retry,
    refetchInterval: (q) => (q.state.data?.some((r) => appMoves(appOf(r))) ? 10_000 : false),
  })
}

// The page is there while something is offered, and for as long as the project has an app.
export function useAppAccess(pid: string) {
  const offers = useAppOffers(pid)
  const offered = !!offers.data?.apps.length
  const ask = (!!offers.data || offers.isError) && !offered
  const rows = useAppRows(pid, ask)
  return { allowed: offered || (ask && !!rows.data?.length), pending: offers.isPending || (ask && rows.isPending) }
}

export function useApp(pid: string, id: string) {
  return useQuery({
    queryKey: [...appsKey(pid), "app", id],
    queryFn: () => apiFetch<AppRead>(`/project/${pid}/apps/${id}`),
    enabled: !!pid && !!id,
    retry,
    refetchInterval: (q) => {
      const gone = q.state.error instanceof ApiError && q.state.error.status === 404
      return !gone && q.state.data && appMoves(appOf(q.state.data.resource)) ? 5_000 : false
    },
  })
}

// The app a server belongs to. The API then refuses most changes of the server.
export function useServerApp(pid: string): (serverRowId: string) => { id: string; name: string } | undefined {
  const rows = useAppRows(pid, !!useAppOffers(pid).data).data
  return useCallback((serverRowId) => {
    const row = rows?.find((r) => appOf(r).roles?.some((role) => role.serverRowId === serverRowId))
    return row && { id: row.id, name: appOf(row).name }
  }, [rows])
}

// The logins or the log of the last run. Held by the component alone, for a minute at most and never in the query cache.
export function useReveal<T>(pid: string, id: string, what: "logins" | "log") {
  const [value, setValue] = useState<T>()
  const [error, setError] = useState("")
  const [pending, setPending] = useState(false)
  const turn = useRef(0)
  useEffect(() => {
    if (value === undefined) return
    const timer = setTimeout(() => setValue(undefined), 60_000)
    return () => clearTimeout(timer)
  }, [value])
  const show = async () => {
    const mine = ++turn.current
    setPending(true)
    setError("")
    try {
      const answer = await apiFetch<Record<string, T>>(`/project/${pid}/apps/${id}/reveal`, { method: "POST", body: { what } })
      if (turn.current === mine) setValue(answer[what])
    } catch (e) {
      if (turn.current === mine) setError((e as Error).message)
    }
    if (turn.current === mine) setPending(false)
  }
  const hide = () => setValue(undefined)
  return { value, error, pending, show, hide }
}

export type ShownField = AppField & { value: unknown; preset?: string }

// The fields the API reads for these values, by the rules of internal/apps/form.go: showIf looks at earlier fields, and a
// default can name them. preset is undefined when the default has a part that is only known later.
export function shownFields(form: AppField[], typed: Record<string, unknown>): ShownField[] {
  const vars: Record<string, string> = {}
  const expand = (v: unknown) => {
    let known = true
    const text = String(v ?? "").replace(/\$\{form\.([^}]+)\}|\$\{[^}]*\}/g, (_, key?: string) => {
      if (key === undefined || vars[key] === undefined) known = false
      return vars[key ?? ""] ?? ""
    })
    return { known, text }
  }
  return form.flatMap((f): ShownField[] => {
    const wanted = f.showIf && (Array.isArray(f.showIf.equals) ? f.showIf.equals : [f.showIf.equals])
    if (wanted && !wanted.some((v) => String(v) === vars[f.showIf!.key])) return []
    if (f.type === "note") return [{ ...f, label: expand(f.label).text, help: f.help && expand(f.help).text, value: "" }]
    const { known, text } = expand(f.default)
    const preset = known ? text : undefined
    const value = typed[f.key] ?? preset ?? ""
    if (f.type !== "secret" && value !== "") vars[f.key] = String(value)
    return [{ ...f, value, preset }]
  })
}

// What is sent: the fields on the page that were touched, so that the API fills in its own defaults. An empty secret is left
// out: of an installed app the stored one then stays.
export function formValues(fields: ShownField[], typed: Record<string, unknown>): Record<string, unknown> {
  return Object.fromEntries(fields.flatMap((f): [string, unknown][] => {
    if (f.type === "boolean") return [[f.key, String(f.value) === "true"]]
    const v = typed[f.key]
    return f.type === "note" || v === undefined || (f.type === "secret" && v === "") ? [] : [[f.key, v]]
  }))
}

// The steps of a run, in the order of the API. certificate: undefined when it is not known whether the app has one.
export function appSteps(a: App, certificate?: boolean) {
  const steps = [
    ["server", "Creating the servers"], ["rules", "Setting the firewall rules"], ["boot", "Waiting for the servers to start"],
    ["address", "Checking the addresses"], ...(a.cloudName ? [["name", "Setting up the name of this cloud"]] : []),
    ...(certificate === false ? [] : [["certificate", "Getting the certificate"]]),
    ["apply", "Setting up the app"], ["health", "Checking that it answers"], ["open", "Opening it to the network"], ["dns", "Writing the DNS records"],
  ]
  const at = steps.findIndex(([id]) => id === a.step)
  return steps.map(([id, label], i) => ({ id, label, state: i < at ? "done" as const : i === at ? "current" as const : "ahead" as const }))
}
