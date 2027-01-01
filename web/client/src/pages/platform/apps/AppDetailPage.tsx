// An installed app: how far its run is, what is left to do, its links and logins, and every change of it.
import { useState } from "react"
import { Link, useNavigate, useParams } from "react-router-dom"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Circle, CircleAlert, CircleCheck, ExternalLink, LoaderCircle, Trash2 } from "lucide-react"
import { CopyButton, DetailItem, DetailList } from "@/components/detail-list"
import { EmptyState } from "@/components/empty-state"
import { PageHeader } from "@/components/layout/PageHeader"
import { StatusBadge } from "@/components/status-badge"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Skeleton } from "@/components/ui/skeleton"
import { ApiError, apiFetch } from "@/lib/api"
import { useProjectId, useServiceScope } from "@/lib/hooks"
import { TodoItems } from "@/pages/network/TodoItems"
import { openItems } from "@/pages/network/certificates"
import { useProjectRight } from "@/pages/org/useOrg"
import { AppChangeDialog, type AppChange } from "./AppChangeDialog"
import { AppCrumbs } from "./AppParts"
import { API_ACCESS, MANAGE, appBusy, appOf, appSteps, appsKey, useApp, useAppOffers, useReveal, type App, type AppLogin, type AppOffer, type AppRead } from "./apps"

export default function AppDetailPage() {
  const pid = useProjectId()
  const { resourceId = "" } = useParams()
  const app = useApp(pid, resourceId)
  const gone = app.error instanceof ApiError && app.error.status === 404
  if (app.isLoading) return <><PageHeader title="App" eyebrow="Platform" /><Skeleton className="h-64" /></>
  if (!app.data || gone) {
    return (
      <>
        <PageHeader title="App" eyebrow="Platform" />
        <EmptyState title={gone ? "This app does not exist any more" : "The app could not be read"} hint={gone ? undefined : app.error?.message}
          action={<Button asChild variant="outline"><Link to={`/p/${pid}/apps`}>All apps</Link></Button>} />
      </>
    )
  }
  // Another app starts with no dialog open and no secret shown.
  return <AppDetail key={`${pid} ${resourceId}`} pid={pid} read={app.data} />
}

const Section = ({ title, children }: { title: string; children: React.ReactNode }) => (
  <section aria-label={title} className="grid min-w-0 gap-3 border bg-card p-4 text-sm">
    <h2 className="font-semibold">{title}</h2>
    {children}
  </section>
)

function AppDetail({ pid, read }: { pid: string; read: AppRead }) {
  const { resource } = read
  const app = appOf(resource)
  const qc = useQueryClient()
  const scope = useServiceScope(pid, resource.serviceId)
  const offer = useAppOffers(pid).data?.apps.find((o) => o.name === app.app)
  const canManage = useProjectRight(pid, MANAGE)
  const canReveal = useProjectRight(pid, API_ACCESS)
  const [dialog, setDialog] = useState<"settings" | "update" | "retry" | "delete">()

  const refresh = () => {
    void qc.invalidateQueries({ queryKey: [...appsKey(pid), "app", resource.id] })
    void qc.invalidateQueries({ queryKey: ["cloud", pid, "APP"] })
  }
  const send = async (change: AppChange) => {
    await apiFetch(`/project/${pid}/cloud/${resource.id}/action`, { method: "POST", cloud: scope, body: change })
    refresh()
  }
  const act = useMutation({ mutationFn: send, gcTime: 0, onError: (e) => toast.error(e.message) })

  const atRest = app.status === "RUNNING" || app.status === "FAILED"
  const again = app.installed ? "Repair" : "Try again"
  const retry = () => (read.onceNeeded.length ? setDialog("retry") : act.mutate({ action: "RETRY", data: {} }))
  const hasSettings = read.form.some((f) => f.type !== "note" && !f.fixed && !f.once)
  const todo = openItems(read.todo)
  const links = read.links.filter((l) => /^https?:\/\//i.test(l.url))
  const values = app.values ?? {}

  return (
    <>
      <PageHeader
        title={app.name}
        breadcrumb={<AppCrumbs page={app.name} />}
        description={`${app.title} ${app.version}`}
        actions={canManage && (
          <>
            {hasSettings && <Button variant="outline" size="sm" disabled={appBusy(app)} onClick={() => setDialog("settings")}>Settings</Button>}
            {app.status !== "DELETING" && <Button variant="outline" size="sm" disabled={!atRest || act.isPending} onClick={retry}>{again}</Button>}
            <Button variant="outline" size="sm" onClick={() => setDialog("delete")}><Trash2 className="size-4" /> Delete</Button>
          </>
        )}
      />
      <div className="grid gap-5">
        <Progress app={app} offer={offer} />
        {app.status === "FAILED" && <Log pid={pid} id={resource.id} allowed={canReveal} />}

        {todo.length > 0 && app.status !== "DELETING" && (
          <Section title="Left for you to do">
            <TodoItems items={todo} extra={(i) => i.replace?.length && canManage ? (
              <Button variant="outline" size="sm" className="w-fit" disabled={appBusy(app) || act.isPending}
                onClick={() => act.mutate({ action: "SET_VALUES", data: { values, replace: { [i.id]: i.replace } } })}>
                Replace<span className="sr-only"> the {i.title}</span>
              </Button>
            ) : null} />
          </Section>
        )}

        {read.update && canManage && (
          <Section title={`Version ${read.update} is available`}>
            <p className="text-muted-foreground">Make a backup of the server first: the portal cannot go back to the version before.</p>
            <Button size="sm" className="w-fit" disabled={!atRest} onClick={() => setDialog("update")}>Update to {read.update}</Button>
          </Section>
        )}

        {links.length > 0 && (
          <Section title="Links">
            <ul className="grid gap-2">
              {links.map((l) => (
                <li key={`${l.label} ${l.url}`}>
                  <a className="inline-flex items-center gap-1.5 font-medium underline underline-offset-4 wrap-anywhere" href={l.url} target="_blank" rel="noreferrer noopener">
                    {l.label} <ExternalLink className="size-3.5" aria-hidden="true" /><span className="sr-only">(opens in a new tab)</span>
                  </a>
                  <span className="block text-xs text-muted-foreground wrap-anywhere">{l.url}</span>
                </li>
              ))}
            </ul>
          </Section>
        )}
        {read.logins.length > 0 && <Logins pid={pid} id={resource.id} logins={read.logins} allowed={canReveal} />}
        {read.notes.length > 0 && <Section title="Good to know"><ul className="grid gap-2 wrap-anywhere">{read.notes.map((n) => <li key={n}>{n}</li>)}</ul></Section>}

        <Section title="Servers">
          <DetailList>
            {(app.roles ?? []).map((r) => (
              <DetailItem key={r.name} label={r.name}>
                {r.serverRowId ? <Link className="font-medium underline underline-offset-4" to={`/p/${pid}/servers/${r.serverRowId}`}>Open the server</Link> : "Not there yet"}
                <span className="text-muted-foreground"> {[r.flavorId, `${r.diskGiB} GiB`, r.publicIp, r.privateIp].filter(Boolean).join(" · ")}</span>
              </DetailItem>
            ))}
          </DetailList>
        </Section>
      </div>

      {dialog === "settings" && <AppChangeDialog action="SET_VALUES" title="Settings" text="The app is set up again with these values. It can be away for a moment." app={app} form={read.form} nameField={read.cloudNameField} once={[]}
        cloudEnding={read.cloudEnding} send={send} onClose={() => setDialog(undefined)} />}
      {dialog === "update" && <AppChangeDialog action="UPDATE" title={`Update to ${read.update}`} text="Make a backup of the server first. The app can be away while it is updated, and the portal cannot go back to the version before."
        app={app} form={read.updateForm} version={read.update} once={[]} cloudEnding="" send={send} onClose={() => setDialog(undefined)} />}
      {dialog === "retry" && <AppChangeDialog action="RETRY" title={again} text={`The portal does not keep a one-time secret after it was used. ${app.installed ? "Leave it empty if the app does not need it again." : "Enter it again."}`} app={app} form={read.form} once={read.onceNeeded}
        cloudEnding="" send={send} onClose={() => setDialog(undefined)} />}
      {dialog === "delete" && <DeleteDialog pid={pid} read={read} onClose={() => { setDialog(undefined); refresh() }} />}
    </>
  )
}

const STATUS: Record<App["status"], string> = {
  INSTALLING: "The app is being installed", WAITING: "The app waits for you", RUNNING: "The app is running", UPDATING: "The app is being changed",
  FAILED: "The app needs your attention", DELETING: "The app is being deleted",
}

// The sentence is read out when it changes. The steps are for a run: a running app has none.
function Progress({ app, offer }: { app: App; offer?: AppOffer }) {
  const run = app.status === "INSTALLING" || app.status === "WAITING" || app.status === "UPDATING" || app.status === "FAILED"
  const steps = run ? appSteps(app, offer && offer.roles.some((r) => r.certificate)) : []
  const now = steps.find((s) => s.state === "current")
  const failed = app.status === "FAILED"
  return (
    <section aria-label="Status" className="grid gap-3 border bg-card p-4 text-sm">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <StatusBadge status={app.status} />
        <p role="status">{STATUS[app.status] ?? app.status}{now && `: ${now.label.toLowerCase()}`}.</p>
      </div>
      {app.message && <p className={failed ? "text-destructive-text wrap-anywhere" : "text-muted-foreground wrap-anywhere"} role={failed ? "alert" : undefined}>{app.message}</p>}
      {now && (
        <ol className="grid gap-1.5" aria-label="Steps">
          {steps.map((s) => {
            const Icon = s.state === "done" ? CircleCheck : s.state === "ahead" ? Circle : failed || app.status === "WAITING" ? CircleAlert : LoaderCircle
            return (
              <li key={s.id} aria-current={s.state === "current" ? "step" : undefined} className={s.state === "ahead" ? "flex items-center gap-2 text-muted-foreground" : "flex items-center gap-2"}>
                <Icon className={s.state === "done" ? "size-4 text-success-text" : Icon === LoaderCircle ? "size-4 animate-spin motion-reduce:animate-none" : "size-4"} aria-hidden="true" />
                {s.label}{s.state === "done" && <span className="sr-only">, done</span>}
              </li>
            )
          })}
        </ol>
      )}
    </section>
  )
}

const Missing = ({ id, what }: { id: string; what: string }) => <p id={id} className="text-muted-foreground">To see {what} you need the permission {API_ACCESS} in this project.</p>

function Logins({ pid, id, logins, allowed }: { pid: string; id: string; logins: AppLogin[]; allowed?: boolean }) {
  const reveal = useReveal<AppLogin[]>(pid, id, "logins")
  const shown = reveal.value
  return (
    <Section title="Logins">
      <DetailList>
        {(shown ?? logins).map((l) => (
          <DetailItem key={`${l.label} ${l.user}`} label={l.label}>
            <span className="block">User: <span className="font-mono">{l.user}</span></span>
            <span className="flex items-center gap-1.5">Password: {shown
              ? <><span className="font-mono break-all">{l.password}</span><CopyButton value={l.password ?? ""} label={`password of ${l.label}`} secret /></>
              : <span aria-label="hidden" role="img">••••••••</span>}</span>
          </DetailItem>
        ))}
      </DetailList>
      <div className="flex flex-wrap items-center gap-3">
        {shown ? <Button variant="outline" size="sm" onClick={reveal.hide}>Hide</Button>
          : <Button variant="outline" size="sm" disabled={!allowed || reveal.pending} aria-describedby={allowed === false ? "app-logins-why" : undefined} onClick={() => void reveal.show()}>Show</Button>}
        {shown && <p role="status" className="text-muted-foreground">Hidden again after a minute.</p>}
      </div>
      {allowed === false && <Missing id="app-logins-why" what="the passwords" />}
      {reveal.error && <p role="alert" className="text-destructive-text">{reveal.error}</p>}
    </Section>
  )
}

function Log({ pid, id, allowed }: { pid: string; id: string; allowed?: boolean }) {
  const reveal = useReveal<string>(pid, id, "log")
  return (
    <Section title="Log of the last run">
      {reveal.value === undefined
        ? <Button variant="outline" size="sm" className="w-fit" disabled={!allowed || reveal.pending} aria-describedby={allowed === false ? "app-log-why" : undefined} onClick={() => void reveal.show()}>Show log</Button>
        : <>
          <pre role="region" aria-label="Log" tabIndex={0} className="max-h-96 overflow-auto bg-muted p-3 font-mono text-xs">{reveal.value || "The log is empty."}</pre>
          <Button variant="outline" size="sm" className="w-fit" onClick={reveal.hide}>Hide log</Button>
        </>}
      {allowed === false && <Missing id="app-log-why" what="the log" />}
      {reveal.error && <p role="alert" className="text-destructive-text">{reveal.error}</p>}
    </Section>
  )
}

function DeleteDialog({ pid, read, onClose }: { pid: string; read: AppRead; onClose: () => void }) {
  const app = appOf(read.resource)
  const navigate = useNavigate()
  const qc = useQueryClient()
  const scope = useServiceScope(pid, read.resource.serviceId)
  const [typed, setTyped] = useState("")
  const del = useMutation({
    mutationFn: () => apiFetch(`/project/${pid}/cloud/${read.resource.id}`, { method: "DELETE", cloud: scope }),
    onSuccess: () => {
      toast.success(`${app.name} is deleted`)
      for (const type of ["APP", "SERVER"]) void qc.invalidateQueries({ queryKey: ["cloud", pid, type] })
      navigate(`/p/${pid}/apps`)
    },
  })
  const elsewhere = read.elsewhere ?? []
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto">
        <form className="grid gap-4" onSubmit={(e) => { e.preventDefault(); if (typed === app.name) del.mutate() }}>
          <DialogHeader>
            <DialogTitle>Delete {app.name}</DialogTitle>
            <DialogDescription>This cannot be undone. These go with the app:</DialogDescription>
          </DialogHeader>
          <ul className="list-disc pl-5 text-sm">
            {(app.roles ?? []).map((r) => (
              <li key={r.name}>the server{app.roles!.length > 1 && ` ${r.name}`} with its disk, its data and its backups{r.publicIp && `, and its public address ${r.publicIp}`}</li>
            ))}
            <li>the logins and the settings of the app</li>
            <li>its certificates and the DNS records that the portal wrote for it</li>
          </ul>
          {elsewhere.length > 0 && (
            <div className="grid gap-2 border border-border-strong p-3 text-sm">
              <p className="font-medium">Remove these records yourself, where your domain is:</p>
              <ul className="grid gap-1 font-mono text-xs wrap-anywhere">
                {elsewhere.map((r) => <li key={`${r.name} ${r.type}`}>{r.type} {r.name} {(r.values ?? []).join(", ")}</li>)}
              </ul>
            </div>
          )}
          <div className="grid gap-2">
            <Label htmlFor="app-delete-name">Type {app.name} to confirm</Label>
            <Input id="app-delete-name" value={typed} autoComplete="off" onChange={(e) => setTyped(e.target.value)} />
          </div>
          {del.error && <p role="alert" className="text-sm text-destructive-text">{del.error.message}</p>}
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" variant="destructive" disabled={typed !== app.name || del.isPending}>{del.isPending ? "Deleting…" : "Delete"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
