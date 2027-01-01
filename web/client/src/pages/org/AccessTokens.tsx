import { useId, useMemo, useState } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQuery } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { Copy, KeyRound, Plus, Trash2 } from "lucide-react"
import { toast } from "sonner"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { EmptyState } from "@/components/empty-state"
import { PageHeader } from "@/components/layout/PageHeader"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { ApiError, apiFetch } from "@/lib/api"
import { config } from "@/lib/config"
import { copy } from "@/lib/copy"
import { fmtDateTime } from "@/lib/format"
import { useUIMenu } from "@/lib/hooks"
import { Snippet } from "@/pages/platform/SandboxApiKeys"

export type ProjectToken = {
  id: string
  name: string
  level: string
  hint: string
  createdAt: string
  expiresAt: string
  lastUsedAt?: string
  madeBy: string
}

export type ServiceAccount = {
  id: string
  name: string
  level: string
  madeBy: string
  disabled: boolean
  disabledReason?: string
}

const DAY = 86_400_000
const DISABLED = "The operator has disabled new project tokens."
const LEVELS = [
  ["Metrics", "can only read this project’s metrics, for a monitoring system such as Prometheus."],
  ["Read", "can view cloud resources but cannot get credentials or run actions, even to list data."],
  ["Manage", "can also change or delete resources and get cluster logins, but not S3 keys."],
  ["Full", "can manage resources, get cluster logins and read S3 keys, but cannot manage members or billing."],
]

// metrics offers the level Metrics. Only a token can have it, never a service account.
export function LevelPicker({ level, onChange, disabled, maxLevel, metrics }: {
  level: string; onChange: (level: string) => void; disabled: boolean; maxLevel?: string; metrics?: boolean
}) {
  const choices = LEVELS.slice(metrics ? 0 : 1, maxLevel ? LEVELS.findIndex(([label]) => label.toLowerCase() === maxLevel) + 1 : undefined)
  return (
    <fieldset className="grid gap-2 text-sm" disabled={disabled}>
      <legend className="mb-2 font-medium">Level</legend>
      {choices.map(([label, description]) => (
        <label key={label} className="flex cursor-pointer items-start gap-2">
          <input type="radio" className="mt-1 accent-primary" name="level" value={label.toLowerCase()} checked={level === label.toLowerCase()} onChange={(e) => onChange(e.target.value)} />
          <span><strong>{label}</strong> {description}</span>
        </label>
      ))}
      {level !== "metrics" && <p className="text-warning-text">S3 keys and cluster logins can still work after the token expires or is revoked.</p>}
    </fieldset>
  )
}

function tokenPath(pid: string, account?: ServiceAccount) {
  const owner = account ? `/service-accounts/${encodeURIComponent(account.id)}` : ""
  return `/project/${pid}${owner}/access-tokens`
}

// The scrape job for one project. It names the file that holds the token, never the token.
function prometheusJob(metricsUrl: string) {
  const { protocol, host, pathname } = new URL(metricsUrl)
  return `scrape_configs:
  - job_name: proxcloud-project
    scrape_interval: 60s
    scheme: ${protocol.slice(0, -1)}
    metrics_path: ${pathname}
    authorization:
      credentials_file: /etc/prometheus/proxcloud-token
    static_configs:
      - targets: ["${host}"]`
}

function CreateDialog({ pid, account, refresh, close, onDisabled }: {
  pid: string; account?: ServiceAccount; refresh: () => void; close: () => void; onDisabled: () => void
}) {
  const id = useId()
  const [name, setName] = useState("")
  const [level, setLevel] = useState("read")
  const [days, setDays] = useState("30")
  const [today] = useState(() => new Date().toISOString().slice(0, 10))
  const [date, setDate] = useState("")
  const [pending, setPending] = useState(false)
  const [error, setError] = useState("")
  const [secret, setSecret] = useState("")
  const api = new URL(config.apiUrl, window.location.origin).href.replace(/\/$/, "")
  const metrics = useUIMenu(pid).data?.projectMetrics === true
  const mcp = api.replace(/\/api\/v1$/, "") + "/mcp"

  // Keep the one-time response out of the query and mutation caches. Closing unmounts this dialog.
  async function create() {
    if (pending || !name.trim()) return
    setPending(true)
    setError("")
    try {
      const expiresAt = days === "date" ? `${date}T23:59:59Z` : new Date(Date.now() + Number(days) * DAY).toISOString()
      const result = await apiFetch<{ token: string }>(tokenPath(pid, account), {
        method: "POST", body: { name: name.trim(), level, expiresAt },
      })
      setSecret(result.token)
      refresh()
    } catch (e) {
      // The same status also covers a missing permission. In that case show the API's reason and let them retry.
      if (e instanceof ApiError && e.status === 403 && e.message === DISABLED) onDisabled()
      else setError(e instanceof Error ? e.message : "Could not create the token.")
    } finally {
      setPending(false)
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && !pending && close()}>
      <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto" onInteractOutside={(e) => { if (secret) e.preventDefault() }}>
        <DialogHeader>
          <DialogTitle>{secret ? "Access token created" : "New access token"}</DialogTitle>
          <DialogDescription className="wrap-anywhere">
            {account && `Service account: ${account.name}. `}
            {secret ? "Copy this token now and store it securely. You won’t see it again." :
              "Choose a level you hold in this project. No level opens your account, your organization or another project."}
          </DialogDescription>
        </DialogHeader>
        {secret ? (
          <>
            <div className="grid gap-2">
              <Label htmlFor={`${id}-token`}>Access token</Label>
              <div className="flex items-center gap-2">
                <Input id={`${id}-token`} readOnly value={secret} className="font-mono text-xs" onFocus={(e) => e.currentTarget.select()} />
                <Button variant="outline" size="icon-sm" aria-label="Copy access token" onClick={() => void copy("Access token", secret)}>
                  <Copy aria-hidden="true" />
                </Button>
              </div>
            </div>
            {level === "metrics" ? (
              <div className="grid grid-cols-1 gap-2 text-sm">
                <p className="wrap-anywhere">Save the token in <code>/etc/prometheus/proxcloud-token</code> on your Prometheus server, in a file that only Prometheus can read. Then add this job to <code>prometheus.yml</code>:</p>
                <Snippet label="Prometheus job" text={prometheusJob(`${api}/project/${encodeURIComponent(pid)}/metrics`)} />
                <p><Link className="underline" to="/docs/guides/project-metrics" target="_blank" rel="noopener noreferrer">Project metrics guide</Link></p>
              </div>
            ) : <div className="grid grid-cols-1 gap-2 text-sm">
              <p>Set <code>PROJECT_TOKEN</code> in your environment. Count resources with curl:</p>
              <Snippet label="curl example" text={`curl -H "Authorization: Bearer $PROJECT_TOKEN" \\\n  "${api}/project/${encodeURIComponent(pid)}/resources/counts"`} />
              <p>For an MCP client that expands environment variables:</p>
              <Snippet label="MCP example" text={JSON.stringify({ mcpServers: { proxcloud: {
                type: "http", url: mcp, headers: { Authorization: "Bearer ${PROJECT_TOKEN}" },
              } } }, null, 2)} />
            </div>}
            <DialogFooter><Button onClick={close}>Done</Button></DialogFooter>
          </>
        ) : (
          <form className="grid grid-cols-1 gap-4" onSubmit={(e) => { e.preventDefault(); void create() }}>
            <div className="grid gap-2">
              <Label htmlFor={`${id}-name`}>Name</Label>
              <Input id={`${id}-name`} required disabled={pending} maxLength={100} placeholder="Nightly inventory" value={name} onChange={(e) => setName(e.target.value)} />
            </div>
            <LevelPicker level={level} onChange={setLevel} disabled={pending} maxLevel={account?.level} metrics={metrics} />
            {level === "metrics" && !account && (
              <p role="status" className="text-sm text-warning-text">This token stops working when you leave the project. To keep monitoring going, use a token of a service account instead.</p>
            )}
            <div className="grid gap-2">
              <Label htmlFor={`${id}-days`}>Expires after</Label>
              <Select value={days} onValueChange={setDays} disabled={pending}>
                <SelectTrigger id={`${id}-days`} className="w-full"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="30">30 days</SelectItem>
                  <SelectItem value="90">90 days</SelectItem>
                  <SelectItem value="date">Choose a date</SelectItem>
                </SelectContent>
              </Select>
              {days === "date" && (
                <>
                  <Label htmlFor={`${id}-date`}>Expiry date (end of day UTC)</Label>
                  <Input id={`${id}-date`} type="date" required disabled={pending} min={today} value={date} onChange={(e) => setDate(e.target.value)} />
                </>
              )}
            </div>
            {error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">{error}</p>}
            <DialogFooter>
              <Button type="button" variant="outline" disabled={pending} onClick={close}>Cancel</Button>
              <Button type="submit" disabled={pending || !name.trim()}>{pending ? "Creating…" : "Create token"}</Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  )
}

export function AccountTokens({ pid, account, creators }: { pid: string; account: ServiceAccount; creators: Map<string, string> }) {
  const tokens = useQuery({
    queryKey: ["service-account-tokens", pid, account.id],
    queryFn: () => apiFetch<ProjectToken[]>(tokenPath(pid, account)),
    retry: false, gcTime: 0,
  })
  const denied = tokens.error instanceof ApiError && [401, 403, 404].includes(tokens.error.status)
  return (
    <>
      {tokens.isPending && <p role="status">Loading access tokens…</p>}
      {tokens.error && <p role="alert" className="text-sm text-destructive-text">
        Could not load access tokens: {tokens.error.message} <Button variant="outline" size="sm" onClick={() => void tokens.refetch()}>Retry</Button>
      </p>}
      {!denied && tokens.data && <AccessTokens pid={pid} account={account} creators={creators} tokens={tokens.data} refresh={() => void tokens.refetch()} />}
    </>
  )
}

export function AccessTokens({ pid, tokens, refresh, account, creators }: {
  pid: string; tokens: ProjectToken[]; refresh: () => void; account?: ServiceAccount; creators?: Map<string, string>
}) {
  const [creating, setCreating] = useState(false)
  const [disabled, setDisabled] = useState(false)
  const [target, setTarget] = useState<ProjectToken | null>(null)
  const revoke = useMutation({
    mutationFn: (t: ProjectToken) => apiFetch(`${tokenPath(pid, account)}/${encodeURIComponent(t.id)}`, { method: "DELETE" }),
    onSuccess: () => {
      setTarget(null)
      toast.success("Access token revoked")
      refresh()
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const columns = useMemo<ColumnDef<ProjectToken>[]>(() => [
    { accessorKey: "name", header: sortableHeader("Name"), cell: ({ row }) => <span className="font-medium wrap-anywhere">{row.original.name}</span> },
    { accessorKey: "level", header: sortableHeader("Level") },
    { accessorKey: "hint", header: "Hint", cell: ({ row }) => <span className="font-mono text-xs wrap-anywhere">{row.original.hint}</span> },
    ...(creators ? [{ accessorKey: "madeBy", header: "Created by", cell: ({ row }) => (
      <span className="wrap-anywhere">{creators.get(row.original.madeBy) ?? row.original.madeBy}</span>
    ) } satisfies ColumnDef<ProjectToken>] : []),
    { accessorKey: "createdAt", header: sortableHeader("Created"), cell: ({ row }) => fmtDateTime(row.original.createdAt) },
    { accessorKey: "lastUsedAt", header: sortableHeader("Last used"), cell: ({ row }) => row.original.lastUsedAt ? fmtDateTime(row.original.lastUsedAt) : "Never" },
    { accessorKey: "expiresAt", header: sortableHeader("Expires"), cell: ({ row }) => {
      const remaining = Date.parse(row.original.expiresAt) - Date.now()
      return (
        <>
          {fmtDateTime(row.original.expiresAt)}
          {remaining <= 0 ? <span className="block text-destructive-text">Expired</span> :
            remaining <= 7 * DAY && <span className="block text-warning-text">Expires soon</span>}
        </>
      )
    } },
    { id: "actions", header: () => null, meta: { width: "w-28" }, cell: ({ row: { original: t } }) => (
      <Button size="sm" variant="ghost" aria-label={`Revoke ${t.name} (${t.hint})`} onClick={() => setTarget(t)}>
        <Trash2 aria-hidden="true" /> Revoke
      </Button>
    ) },
  ], [creators])

  return (
    <>
      <PageHeader title={account ? `Tokens for ${account.name}` : "Access tokens"} eyebrow={account ? "Service account" : "Project"}
        description={account ? (account.disabled ? "This account is off. Switch it on before creating a token." :
          `Choose a level you hold, up to the account’s level (${account.level}). These tokens keep working when you leave.`) :
          "Your tokens for this project only. A token can never do more than your current permissions allow."}
        actions={<Button size="sm" disabled={disabled || account?.disabled} onClick={() => setCreating(true)}><Plus aria-hidden="true" /> New access token</Button>}
      />
      {disabled && <p role="status" className="mb-4 text-sm text-warning-text">{DISABLED} You can still revoke existing tokens.</p>}
      {tokens.length ? <DataTable columns={columns} data={tokens} /> : <EmptyState icon={KeyRound} title="No access tokens" />}
      {creating && (
        <CreateDialog pid={pid} account={account} refresh={refresh} close={() => setCreating(false)} onDisabled={() => { setDisabled(true); setCreating(false) }} />
      )}
      <Dialog open={!!target} onOpenChange={(open) => !open && !revoke.isPending && setTarget(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Revoke access token?</DialogTitle>
            <DialogDescription className="wrap-anywhere">
              “{target?.name}” ({target?.hint}) will stop working immediately. Work already in progress continues.
              Rotate any S3 keys or cluster logins separately.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" disabled={revoke.isPending} onClick={() => setTarget(null)}>Cancel</Button>
            <Button variant="destructive" disabled={revoke.isPending} onClick={() => target && revoke.mutate(target)}>
              {revoke.isPending ? "Revoking…" : "Revoke"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
