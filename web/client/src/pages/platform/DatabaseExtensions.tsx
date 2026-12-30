import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { ApiError } from "@/lib/api"

type Extension = {
  name: string
  description: string
  installedVersion: string
  defaultVersion: string
  missing: string[]
  unavailable?: string
}

type Catalog = { database: string; databases: string[]; extensions: Extension[] }
type Props = {
  identity: string
  act: (action: string, data: Record<string, unknown>) => Promise<{ result?: Catalog }>
}

function ExtensionError({ error }: { error: Error }) {
  const details = error instanceof ApiError ? error.details as { reason?: string } | undefined : undefined
  return (
    <div role="alert" className="grid gap-2 text-sm [overflow-wrap:anywhere]">
      <p className="text-destructive"><bdi>{error.message}</bdi></p>
      {details?.reason === "extensions_unreachable" && <>
        <p>Use the writer address under Connection to connect to the logical database yourself. Check the list first.</p>
        <code>SELECT name, default_version, installed_version FROM pg_available_extensions ORDER BY name;</code>
        <p>Replace pg_trgm with the extension name. Run only the command you need.</p>
        <code>CREATE EXTENSION IF NOT EXISTS "pg_trgm";</code>
        <p>Disabling removes the extension’s functions, types and operators. Applications that use them will break.</p>
        <code>DROP EXTENSION "pg_trgm" RESTRICT;</code>
      </>}
    </div>
  )
}

export function DatabaseExtensions({ identity, act }: Props) {
  const qc = useQueryClient()
  const [database, setDatabase] = useState("")
  const [target, setTarget] = useState<Extension & { database: string }>()
  const [approved, setApproved] = useState<string[]>([])
  const key = ["database-extensions", identity, database]
  async function request(action: string, data: Record<string, unknown>) {
    const { result } = await act(action, data)
    if (!result?.database || (data.database && result.database !== data.database) || !Array.isArray(result.extensions)) {
      throw new Error("Could not confirm the list of extensions. Refresh before trying again.")
    }
    return result
  }
  const list = useQuery({
    queryKey: key, retry: false, staleTime: 0, gcTime: 0,
    queryFn: () => request("LIST_EXTENSIONS", database ? { database } : {}),
  })
  const catalog = list.data
  const unavailable = catalog?.extensions.filter((item) => item.unavailable).map((item) => item.name) ?? []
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
  const verb = target?.installedVersion ? "Disable" : "Enable"
  return (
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
          <p className="text-muted-foreground">Enable and Disable apply only to this logical database and do not restart it. Cluster-managed extensions are read-only here.</p>
          <ul className="divide-y">
            {catalog.extensions.map((item) => {
              const enabled = !!item.installedVersion
              const reason = item.unavailable
              return (
                <li key={item.name} className="flex flex-wrap items-center justify-between gap-2 py-3">
                  <div className="min-w-0 flex-1 basis-52 [overflow-wrap:anywhere]">
                    <bdi className="font-mono font-medium">{item.name}</bdi>
                    <span className="ml-2 text-xs">{enabled ? `Enabled · ${item.installedVersion}` : item.defaultVersion}</span>
                    <p className="text-muted-foreground"><bdi>{item.description}</bdi></p>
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
                  : `PostgreSQL will install version ${target.defaultVersion} in its default schema.`}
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
            <DialogFooter>
              <Button variant="outline" disabled={change.isPending} onClick={() => select()}>Cancel</Button>
              {!change.isError && <Button variant={target.installedVersion ? "destructive" : "default"}
                disabled={busy || list.isError || target.database !== catalog.database || target.missing.some((n) => !approved.includes(n))}
                onClick={() => change.mutate(target)}>
                {change.isPending ? "Working…" : verb}
              </Button>}
            </DialogFooter>
          </DialogContent>
        </Dialog>}
      </CardContent>
    </Card>
  )
}
