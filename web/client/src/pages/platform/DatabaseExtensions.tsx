import { useEffect, useRef, useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { ApiError } from "@/lib/api"
import { fmtDateTime } from "@/lib/format"
import { DatabaseRuntime } from "./DatabaseRuntime"
import { postgresStatus, type RuntimeCatalog, type RuntimeProps } from "./runtimePolicy"

type Extension = {
  name: string
  description: string
  installedVersion: string
  defaultVersion: string
  missing: string[]
  unavailable?: string
  runtimeNote?: string
}

type Catalog = RuntimeCatalog & { extensions: Extension[] }
type Props = RuntimeProps & {
  identity: string
  readStatistics?: (database: string) => Promise<unknown>
}

function ExtensionError({ error }: { error: Error }) {
  const details = error instanceof ApiError ? error.details as { reason?: string } | undefined : undefined
  return (
    <div role="alert" className="grid gap-2 text-sm [overflow-wrap:anywhere]">
      <p className="text-destructive"><bdi>{error.message}</bdi></p>
      {details?.reason === "extensions_unreachable" && <>
        <p>Use the writer address under Connection to connect to the logical database yourself. Check the list first.</p>
        <code>SELECT name, default_version, installed_version FROM pg_available_extensions ORDER BY name;</code>
        <p>This example is for pg_trgm. Do not substitute an extension that needs cluster startup configuration or a separate package.</p>
        <code>CREATE EXTENSION IF NOT EXISTS "pg_trgm";</code>
        <p>Disabling removes the extension’s functions, types and operators. Applications that use them will break.</p>
        <code>DROP EXTENSION "pg_trgm" RESTRICT;</code>
      </>}
    </div>
  )
}

export function DatabaseExtensions({ identity, readStatistics, ...runtime }: Props) {
  const { db, act } = runtime
  const canList = db.engine === "postgresql" && db.status === "READY" && !db.system_image_updating
  const qc = useQueryClient()
  const [database, setDatabase] = useState("")
  const [target, setTarget] = useState<Extension & { database: string }>()
  const [approved, setApproved] = useState<string[]>([])
  const key = ["database-extensions", identity, database]
  // Read again when the cluster changes under the list, without losing the chosen database or an open dialog.
  const revision = JSON.stringify([db.version, db.postgresql_options, db.query_statistics])
  const seen = useRef(revision)
  useEffect(() => {
    if (seen.current === revision) return
    seen.current = revision
    void qc.invalidateQueries({ queryKey: ["database-extensions", identity] })
    void qc.invalidateQueries({ queryKey: ["database-query-statistics", identity] })
  }, [qc, identity, revision])
  async function request(action: string, data: Record<string, unknown>) {
    const result = (await act(action, data)).result as Catalog | undefined
    if (!result?.database || (data.database && result.database !== data.database) || !Array.isArray(result.databases) || !Array.isArray(result.extensions)) {
      throw new Error("Could not confirm the list of extensions. Refresh before trying again.")
    }
    return result
  }
  const list = useQuery({
    queryKey: key, enabled: canList, retry: false, staleTime: 0, gcTime: 0,
    queryFn: () => request("LIST_EXTENSIONS", database ? { database } : {}),
    refetchInterval: ({ state }) => Object.values(state.data?.options ?? {}).includes("applying") ? 15_000 : false,
  })
  const catalog = list.data
  function hold(item: Extension) {
    if (item.unavailable || item.installedVersion) return item.unavailable
    if ((item.name === "postgis" || item.name === "pg_cron") && postgresStatus(item.name, db, catalog) !== "Applied") {
      return "The cluster package is not ready. Check Cluster settings."
    }
    if (item.name === "pg_cron" && db.postgresql_options?.pg_cron?.database !== catalog?.database) return "Choose the scheduler database first."
  }
  const unavailable = catalog?.extensions.filter(hold).map((item) => item.name) ?? []
  const change = useMutation({
    retry: false,
    mutationFn: (item: Extension & { database: string }) => {
      const data = { database: item.database, name: item.name }
      return item.installedVersion ? request("DISABLE_EXTENSION", data)
        : request("ENABLE_EXTENSION", { ...data, dependencies: approved })
    },
    onSuccess: (result) => {
      qc.setQueryData(key, result)
      setTarget(undefined)
    },
    onError: (error) => {
      const details = error instanceof ApiError ? error.details as { reason?: string } | undefined : undefined
      if (details?.reason === "extension_unavailable") void list.refetch()
    },
  })
  function select(item?: Extension) {
    change.reset()
    setApproved([])
    setTarget(item && catalog ? { ...item, database: catalog.database } : undefined)
  }
  const busy = list.isFetching || change.isPending
  // A new dialog only when the requested settings change, never for a change of their status.
  const settings = <DatabaseRuntime {...runtime} key={JSON.stringify([db.replicas, db.mariadb_plugins?.requested, db.query_statistics,
    Object.entries(db.postgresql_options ?? {}).map(([name, option]) => [name, option.database, option.paused])])}
    catalog={canList && !list.isError ? catalog : undefined} busy={busy} />
  if (!canList) return <>{settings}{db.engine === "postgresql" && <p role="status" className="text-sm">Extensions are available when the database is ready.</p>}</>
  const verb = target?.installedVersion ? "Disable" : "Enable"
  const currentTarget = target && catalog?.extensions.find((item) => item.name === target.name)
  const targetChanged = !!target && (!currentTarget || !!hold(currentTarget) || currentTarget.installedVersion !== target.installedVersion ||
    currentTarget.defaultVersion !== target.defaultVersion || currentTarget.missing.length !== target.missing.length ||
    target.missing.some((name) => !currentTarget.missing.includes(name) || unavailable.includes(name)))
  return <>
    {settings}
    <Card>
      <CardHeader><CardTitle className="text-base">Extensions</CardTitle></CardHeader>
      <CardContent className="grid min-w-0 gap-3 text-sm">
        <div className="flex flex-wrap items-center gap-2">
          {catalog && <>
            <Label htmlFor="extension-db">Logical database</Label>
            <Select value={catalog.database} onValueChange={setDatabase} disabled={busy}>
              <SelectTrigger id="extension-db" className="max-w-full font-mono"><SelectValue /></SelectTrigger>
              <SelectContent>{catalog.databases.map((db) => (
                <SelectItem key={db} value={db}><bdi className="whitespace-pre-wrap break-all">{db}</bdi></SelectItem>
              ))}</SelectContent>
            </Select>
          </>}
          <Button size="sm" variant="outline" disabled={busy} onClick={() => void list.refetch()}>
            {list.isFetching ? "Loading…" : "Refresh"}
          </Button>
          {list.isError && database && <Button size="sm" variant="outline" onClick={() => setDatabase("")}>Back to default database</Button>}
        </div>
        {list.error ? <ExtensionError error={list.error} /> : catalog && <>
          <p className="text-muted-foreground">Enable and Disable apply only to this logical database and do not restart it. An installed version shows what is in this database, not whether a background worker or startup feature is running.</p>
          {readStatistics && catalog.queryStatistics === "available" && <DatabaseQueryStatistics key={catalog.database} identity={identity} database={catalog.database} read={readStatistics} />}
          {catalog.queryStatistics === "unavailable" && <p className="text-muted-foreground" role="status">
            Query statistics is configured, but the selected database is not ready for sampling with the current login. Refresh to check again.
          </p>}
          <ul className="divide-y">
            {catalog.extensions.map((item) => {
              const enabled = !!item.installedVersion
              const reason = hold(item)
              return (
                <li key={item.name} className="flex flex-wrap items-center justify-between gap-2 py-3">
                  <div className="min-w-0 flex-1 basis-52 [overflow-wrap:anywhere]">
                    <bdi className="font-mono font-medium">{item.name}</bdi>
                    <span className="ml-2 text-xs">{enabled ? `Installed · ${item.installedVersion}` : item.defaultVersion ? `Packaged · ${item.defaultVersion}` : "Package not found"}</span>
                    <p className="text-muted-foreground"><bdi>{item.description}</bdi></p>
                    {item.runtimeNote && <p className="text-xs">{item.runtimeNote}</p>}
                    {reason && <p className="text-xs">{reason}</p>}
                  </div>
                  {!reason && <Button size="sm" variant="outline" aria-label={`${enabled ? "Disable" : "Enable"} ${item.name}`}
                    disabled={busy} onClick={() => select(item)}>{enabled ? "Disable" : "Enable"}</Button>}
                </li>
              )
            })}
          </ul>
        </>}
        {target && catalog && <Dialog open onOpenChange={(open) => { if (!open && !change.isPending) select() }}>
          <DialogContent showCloseButton={!change.isPending} className="[overflow-wrap:anywhere]">
            <DialogHeader>
              <DialogTitle>{verb} <bdi>{target.name}</bdi> in <bdi className="whitespace-pre-wrap">{target.database}</bdi>?</DialogTitle>
              <DialogDescription>
                {target.installedVersion
                  ? "This removes the extension’s functions, types and operators. Applications that use them will break. PostgreSQL will refuse if other database objects depend on them."
                  : `PostgreSQL will install version ${target.defaultVersion} in its default schema.${target.runtimeNote ? ` ${target.runtimeNote}` : ""}`}
              </DialogDescription>
            </DialogHeader>
            {target.missing.map((name) => (
              <Label key={name}>
                <Checkbox disabled={change.isPending || unavailable.includes(name)} checked={approved.includes(name)}
                  onCheckedChange={(checked) => setApproved((old) => checked ? [...old, name] : old.filter((n) => n !== name))} />
                Also enable the required extension <bdi>{name}</bdi>{unavailable.includes(name) && " (not available yet)"}
              </Label>
            ))}
            {change.error && <ExtensionError error={change.error} />}
            {targetChanged && !busy && !change.error && <p role="status">The extension offer changed. Close this dialog and check the list again.</p>}
            <DialogFooter>
              <Button variant="outline" disabled={change.isPending} onClick={() => select()}>Cancel</Button>
              {!change.isError && <Button variant={target.installedVersion ? "destructive" : "default"}
                disabled={busy || list.isError || targetChanged || target.database !== catalog.database || target.missing.some((n) => !approved.includes(n))}
                onClick={() => change.mutate(target)}>
                {change.isPending ? "Working…" : verb}
              </Button>}
            </DialogFooter>
          </DialogContent>
        </Dialog>}
      </CardContent>
    </Card>
  </>
}

type StatementStatistic = { queryId: string; calls: string; totalExecMs: number; meanExecMs: number }
type Statistics = { database: string; sampledAt: string; statements: StatementStatistic[] }

function DatabaseQueryStatistics({ identity, database, read }: { identity: string; database: string; read: (database: string) => Promise<unknown> }) {
  const sample = useQuery({
    queryKey: ["database-query-statistics", identity, database], enabled: false, retry: false, gcTime: 0,
    queryFn: async () => {
      const result = await read(database) as Statistics | undefined
      if (result?.database !== database || !Array.isArray(result.statements) || result.statements.length > 10) {
        throw new Error("Could not confirm query statistics for this database.")
      }
      return result
    },
  })
  const ms = new Intl.NumberFormat(undefined, { maximumFractionDigits: 3 })
  return (
    <section className="grid gap-2 rounded-md border p-3" aria-label="Query statistics">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h3 className="font-medium">Query statistics</h3>
        <Button size="sm" variant="outline" disabled={sample.isFetching} onClick={() => void sample.refetch()}>
          {sample.isFetching ? "Reading…" : sample.data ? "Refresh statistics" : "Read statistics"}
        </Button>
      </div>
      <p className="text-muted-foreground">Up to 10 query IDs in this database, ranked by total execution time on the current writer. No SQL text is shown. Counters can change after failover or reset.</p>
      {sample.error ? <ExtensionError error={sample.error} /> : sample.data && <>
        <p className="text-xs text-muted-foreground">Sampled {fmtDateTime(sample.data.sampledAt)}</p>
        {sample.data.statements.length === 0 ? <p>No statement statistics are visible to the database login yet.</p> : (
          <div className="overflow-x-auto">
            <table className="w-full text-left">
              <thead><tr><th scope="col">Query ID</th><th scope="col" className="text-right">Calls</th><th scope="col" className="text-right">Total (ms)</th><th scope="col" className="text-right">Mean (ms)</th></tr></thead>
              <tbody>{sample.data.statements.map((row) => (
                <tr key={row.queryId} className="border-t">
                  <td className="py-1.5 font-mono"><bdi>{row.queryId}</bdi></td>
                  <td className="text-right tabular-nums"><bdi>{row.calls}</bdi></td>
                  <td className="text-right tabular-nums">{ms.format(row.totalExecMs)}</td>
                  <td className="text-right tabular-nums">{ms.format(row.meanExecMs)}</td>
                </tr>
              ))}</tbody>
            </table>
          </div>
        )}
      </>}
    </section>
  )
}
