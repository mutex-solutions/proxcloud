import { useState } from "react"
import { useMutation } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { IDENT_RE, postgres, postgresStatus, profiles, type RuntimeCatalog, type RuntimeProps } from "./runtimePolicy"

type Props = RuntimeProps & { catalog?: RuntimeCatalog; busy: boolean }

export function DatabaseRuntime(props: Props) {
  const { db, choices, manage, catalog, busy } = props
  const [editing, setEditing] = useState(false)
  const maria = db.engine === "mariadb"
  const plugins = db.mariadb_plugins
  const names = Object.keys(postgres).filter((name) => choices.includes(name) || postgresStatus(name, db, catalog) !== "Not requested")
  if (maria ? !plugins && !choices.length : !names.length) return null
  const requested = maria ? plugins?.requested ?? [] : names.filter((name) => postgresStatus(name, db, catalog) !== "Not requested")
  const verified = plugins?.status === "VERIFIED" && plugins.instances > 0 && plugins.verified_instances === plugins.instances &&
    plugins.instances === db.replicas && plugins.verified?.length === requested.length && requested.every((name) => plugins.verified?.includes(name))
  // MariaDB replaces the entire set. Never drop a name that this console does not know.
  const editable = manage && (choices.length > 0 || requested.length > 0) && (!maria || requested.every((name) => profiles.includes(name)))
  const pending = maria ? plugins && !verified : names.some((name) => postgresStatus(name, db, catalog) === "Pending")
  // A rollout needs a whole database. Pausing or resuming pg_cron is a reload, which the API also takes without one.
  const blocked = !!pending || db.status !== "READY" || !!db.system_image_updating
  // What did not come up can itself keep the database from being ready, so the API takes it out without a ready one.
  const removable = maria ? (pending ? requested : []) : requested.filter((name) => postgresStatus(name, db, catalog) === "Failed")
  const disabled = busy || (blocked && !db.postgresql_options?.pg_cron && !removable.length)
  return (
    <Card>
      <CardHeader><CardTitle className="text-base">Cluster settings</CardTitle></CardHeader>
      <CardContent className="grid gap-3 text-sm [overflow-wrap:anywhere]">
        <p className="font-medium">All instances ({db.replicas})</p>
        {maria ? <>
          <p>Requested plugins: {requested.join(", ") || "None"}</p>
          {plugins && <p role="status">{verified ? "Verified" : plugins.status === "FAILED" ? "Failed" : "Pending"} · {plugins.verified_instances} of {plugins.instances} instances verified</p>}
        </> : <>
          <dl className="divide-y">{names.map((name) => {
            const option = db.postgresql_options?.[name]
            return <div key={name} className="flex flex-wrap justify-between gap-2 py-1.5">
              <dt>{postgres[name]} {option?.sql_version}{option?.database && <> in <bdi>{option.database}</bdi></>}</dt>
              <dd>{postgresStatus(name, db, catalog)}</dd>
            </div>
          })}</dl>
          {catalog && <p className="text-muted-foreground">Applied means all instances have the setting and the writer is ready for <bdi>{catalog.database}</bdi>. Install PostGIS and pg_cron separately below.</p>}
        </>}
        {editable && <div><Button size="sm" variant="outline" disabled={disabled} onClick={() => setEditing(true)}>Edit cluster settings</Button></div>}
        {editable && editing && <RuntimeDialog {...props} busy={busy} blocked={blocked} removable={removable} requested={requested} onClose={() => setEditing(false)} />}
      </CardContent>
    </Card>
  )
}

function RuntimeDialog({ db, choices, catalog, requested, removable, busy, blocked, act, onUpdated, onClose }: Props & {
  requested: string[]; removable: string[]; blocked: boolean; onClose: () => void
}) {
  const maria = db.engine === "mariadb"
  // What is on but no longer offered stays listed, so that it can be switched off.
  const names = (maria ? profiles : Object.keys(postgres)).filter((name) => choices.includes(name) || requested.includes(name))
  const cron = db.postgresql_options?.pg_cron
  const databases = catalog?.databases.filter((name) => IDENT_RE.test(name)) ?? []
  const wasPaused = !!cron?.paused || catalog?.options?.pg_cron === "paused"
  const [selected, setSelected] = useState(requested)
  const [database, setDatabase] = useState(cron?.database ?? (databases.includes("app") ? "app" : ""))
  const [paused, setPaused] = useState(wasPaused)
  const [reviewed, setReviewed] = useState(false)
  const scheduling = selected.includes("pg_cron")
  const move = scheduling && database !== cron?.database
  const pauseChange = scheduling && paused !== wasPaused
  const resume = pauseChange && !paused
  const changed = names.filter((name) => selected.includes(name) !== requested.includes(name))
  const restart = changed.length > 0 || move
  const wayBack = !move && changed.every((name) => removable.includes(name))
  const valid = (restart || pauseChange) && (!move || databases.includes(database)) && (!resume || reviewed)
  const save = useMutation({
    retry: false,
    mutationFn: async () => {
      const response = maria ? await act("SET_MARIADB_PLUGINS", { plugins: profiles.filter((name) => selected.includes(name)), confirm: true })
        : await act("SET_POSTGRESQL_OPTIONS", {
          ...(changed.length && { options: Object.fromEntries(changed.map((name) => [name, selected.includes(name)])) }),
          ...(move && { cronDatabase: database }),
          ...(pauseChange && { cronPaused: paused }),
          ...(resume && { jobsReviewed: true }),
          ...(restart && { confirm: true }),
        })
      if (response.result !== "UPDATING" && response.result !== "UNCHANGED") throw new Error("Could not confirm the request. Refresh the database before trying again.")
      return response.result === "UPDATING"
    },
    onSuccess: (updating) => { onClose(); onUpdated(updating) },
  })
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !save.isPending) onClose() }}>
      <DialogContent showCloseButton={!save.isPending} className="max-h-[90vh] overflow-y-auto [overflow-wrap:anywhere]">
        <DialogHeader>
          <DialogTitle>Edit cluster settings</DialogTitle>
          <DialogDescription>Choose the requested {maria ? "plugin profile" : "settings"} for all {db.replicas} {db.replicas === 1 ? "instance" : "instances"}. {maria
            ? "This replaces the entire profile, including removals."
            : "Query statistics and pgAudit manage SQL objects in all connectable databases, including template1. PostGIS and pg_cron add packages only."}</DialogDescription>
        </DialogHeader>
        {blocked && <p role="status">The database is not ready for a restart.{removable.length > 0 && ` You can still switch off ${maria ? "plugins" : "what failed"}.`}{cron && " You can still pause or resume scheduled jobs."}</p>}
        {names.map((name) => <Label key={name}>
          <Checkbox disabled={(blocked && !removable.includes(name)) || save.isPending} checked={selected.includes(name)} onCheckedChange={(checked) => {
            setSelected(checked ? [...selected, name] : selected.filter((n) => n !== name))
          }} />{postgres[name] ?? name}{!choices.includes(name) && " (not offered here any more: you can only switch it off)"}
        </Label>)}
        {scheduling && <>
          <Label htmlFor="cron-db">Scheduler database</Label>
          <Select value={database} onValueChange={(value) => { setDatabase(value); setReviewed(false) }} disabled={blocked || save.isPending || !databases.length}>
            <SelectTrigger id="cron-db"><SelectValue placeholder="Select a logical database" /></SelectTrigger>
            <SelectContent>{databases.map((name) => <SelectItem key={name} value={name}>{name}</SelectItem>)}</SelectContent>
          </Select>
          {!blocked && !databases.length && <p role="status" className="text-sm">Refresh the list of logical databases before selecting a scheduler database.</p>}
          {cron && <Label><Checkbox disabled={save.isPending} checked={paused} onCheckedChange={(checked) => { setPaused(!!checked); setReviewed(false) }} />Pause scheduled jobs</Label>}
          {resume && <Label className="leading-normal"><Checkbox disabled={save.isPending} checked={reviewed} onCheckedChange={(checked) => setReviewed(!!checked)} />
            I reviewed cron.job in {database}. Resuming jobs from a restore can run them twice.
          </Label>}
        </>}
        {restart ? <p role="note" className="text-sm text-warning-text">
          One rolling restart affects all logical databases. Open connections will close.{!maria && " A completed backup is required."}
        </p> : pauseChange && <p role="note" className="text-sm">Scheduled jobs will {paused ? "pause" : "resume"} in {database} without a restart.</p>}
        {save.error && <p role="alert" className="text-sm text-destructive"><bdi>{save.error.message}</bdi></p>}
        <DialogFooter>
          <Button variant="outline" disabled={save.isPending} onClick={onClose}>Cancel</Button>
          <Button disabled={busy || (restart && blocked && !wayBack) || !valid || save.isPending} onClick={() => save.mutate()}>
            {save.isPending ? "Requesting…" : restart ? "Apply and restart" : "Apply changes"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
