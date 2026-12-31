// VaultSettings.tsx: the Managed Vault of an installed platform, from the preparation to the publication, its recovery
// kit, voters, backup and export, a recovery case, and the way out of service before a Remove. GET …/vault decides which step is open. No answer here goes through a form or query cache: the
// key file and the challenge stay in their inputs, the kit and the export go straight into a file.
import { useEffect, useId, useRef, useState } from "react"
import { useQuery, useQueryClient } from "@tanstack/react-query"
import { Link } from "react-router-dom"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { apiFetch } from "@/lib/api"
import { useAdminMe } from "@/lib/auth"
import { fmtBytes, fmtDate, fmtDateTime, timeAgo } from "@/lib/format"
import { useAdminList } from "@/lib/hooks"
import { hasPermission } from "@/lib/permissions"
import { ErrorNote, LINK } from "@/pages/setup/common"
import { CertificateUpload, Field, WriteOnlyToken } from "./ManagedS3Settings"
import { PLATFORM_KEY, type BOM, type Installation } from "./model"
import { VaultPricing } from "./VaultPricing"
import {
  CONTINUE_PHASES, PHASE_LABEL, emptyVaultForm, managedCertificateSecret, secretNameOK, vaultChart, vaultFormToSpec, vaultMissing, vaultProblems, voterHealth, voterRuns,
  type VaultForm, type VaultProgress, type VaultRecoveryView, type VaultSiteStatus, type VaultVoter,
} from "./vaultForm"

const GUIDE = "https://github.com/mutex-solutions/proxcloud/blob/main/docs/"
const REPEAT_MS = 10_000 // between two looks at a step that waits for the cluster; each look writes audit events
const H3 = ({ children }: { children: React.ReactNode }) => <h3 className="border-b pb-1 text-sm font-semibold">{children}</h3>
const Guide = ({ page, children }: { page: string; children: React.ReactNode }) => <a className={LINK} href={GUIDE + page} target="_blank" rel="noreferrer">{children}</a>

function saveFile(blob: Blob, name: string) {
  const a = document.createElement("a")
  a.href = URL.createObjectURL(blob)
  a.download = name
  a.click()
  URL.revokeObjectURL(a.href)
}

// A step that wants its phrase typed. The phrase is cleared once it was used, not when onGo says false: it did not start.
function TypedStep({ phrase, action, disabled, destructive, onGo, children }: {
  phrase: string; action: string; disabled: boolean; destructive?: boolean; onGo: () => false | void; children?: React.ReactNode
}) {
  const id = useId()
  const [typed, setTyped] = useState("")
  return (
    <form className="grid min-w-0 gap-3" aria-label={action} onSubmit={(e) => {
      e.preventDefault()
      if (disabled || typed.trim() !== phrase) return
      if (onGo() !== false) setTyped("")
    }}>
      {children}
      <Label htmlFor={id} className="block leading-snug font-normal wrap-anywhere">Type <span className="font-mono">{phrase}</span> to confirm</Label>
      <div className="flex min-w-0 flex-wrap gap-2">
        <Input id={id} className="min-w-0 flex-1 basis-60 font-mono" autoComplete="off" spellCheck={false} value={typed} onChange={(e) => setTyped(e.target.value)} disabled={disabled} />
        <Button type="submit" variant={destructive ? "destructive" : "default"} disabled={disabled || typed.trim() !== phrase}>{action}</Button>
      </div>
    </form>
  )
}

function Rows({ label, rows }: { label: string; rows: [string, React.ReactNode][] }) {
  return (
    <dl aria-label={label} className="grid min-w-0 text-sm">
      {rows.map(([name, value]) => value ? (
        <div key={name} className="flex min-w-0 flex-col border-b py-1.5 last:border-b-0 sm:flex-row sm:gap-3">
          <dt className="text-muted-foreground sm:w-48 sm:shrink-0">{name}</dt><dd className="min-w-0 flex-1 wrap-anywhere">{value}</dd>
        </div>
      ) : null)}
    </dl>
  )
}

function SetupFields({ value: f, onChange, installation, shown, readOnly }: { value: VaultForm; onChange: (f: VaultForm) => void; installation: Installation; shown: boolean; readOnly: boolean }) {
  const problems = shown ? vaultProblems(f, installation) : []
  const field = (id: string, key: Exclude<keyof VaultForm, "native" | "tlsMode" | "replicas">, label: string, hint: string, placeholder?: string, numeric?: boolean) => (
    <Field id={id} label={label} hint={hint} placeholder={placeholder} inputMode={numeric ? "numeric" : undefined} problems={problems} readOnly={readOnly} value={f[key]} onChange={(v) => onChange({ ...f, [key]: v })} />
  )
  const placement = problems.find((p) => p.field === "vault-replicas")
  return (
    <div className="grid min-w-0 gap-4" data-unsaved={JSON.stringify(f) !== JSON.stringify(emptyVaultForm) || undefined}>
      <div className="grid content-start gap-1.5">
        <Label htmlFor="vault-replicas">Voters</Label>
        <select id="vault-replicas" className="h-9 min-w-0 rounded-md border bg-background px-3 text-sm" value={f.replicas} disabled={readOnly} aria-invalid={placement ? true : undefined}
          aria-describedby={`vault-replicas-hint${placement ? " vault-replicas-error" : ""}`} onChange={(e) => onChange({ ...f, replicas: e.target.value as VaultForm["replicas"] })}>
          <option value="1">One: a restart interrupts Vault</option>
          <option value="3">Three: Vault stays up when one voter is lost</option>
        </select>
        <p id="vault-replicas-hint" className="text-xs text-muted-foreground">
          It cannot change later. Three voters need three system machines on three different Proxmox hosts, each with room for a voter and its disk. A restore needs all three machines, too.
        </p>
        {placement ? <p id="vault-replicas-error" role="alert" className="text-xs text-destructive">{placement.message}</p> : null}
      </div>
      <div className="grid gap-4 sm:grid-cols-2">
        {field("vault-host", "host", "Vault name", "Its own DNS name. It cannot change later.", "vault.example.org")}
        {field("vault-address", "address", "Private address", "A free address of the load balancer range. Only the portal connects to it.", "10.90.0.150")}
        {field("vault-sources", "portalSources", "Portal addresses", "The IPv4 addresses the portal connects from, separated by commas.", "192.0.2.10")}
        {field("vault-size", "sizeGiB", "Disk (GiB)", "The disk of each voter, from 16 GiB.", undefined, true)}
        {field("vault-budget", "snapshotBudgetGiB", "Snapshot budget (GiB)", "What the internal store may hold in all, with the database backups in it. Six copies of the disk must fit.", "128", true)}
      </div>
      <span className="flex items-start gap-2">
        <Checkbox id="vault-native" className="mt-0.5" checked={f.native} disabled={readOnly} onCheckedChange={(on) => onChange({ ...f, native: on === true })} />
        <Label htmlFor="vault-native" className="leading-snug font-normal">Let applications sign in and read secrets (workload edge). It cannot be added later.</Label>
      </span>
      {f.native ? (
        <fieldset className="grid min-w-0 gap-4 border p-3" disabled={readOnly}>
          <legend className="px-1 text-sm font-medium">Workload edge</legend>
          <p className="text-sm">
            It needs the portal&apos;s Vault listener and a Secret with the edge client CA on the seed. Prepare both first.{" "}
            <a className={LINK} href="https://github.com/mutex-solutions/proxcloud/blob/main/deploy/charts/proxcloud-vault/README.md#enroll-or-renew-the-native-edge" target="_blank" rel="noreferrer">What the edge needs</a>
          </p>
          <div className="grid gap-4 sm:grid-cols-2">
            {field("vault-public", "publicAddress", "Public address", "Another free address of the load balancer range. Point the Vault name at it in your DNS.", "10.90.0.151")}
            {field("vault-portal", "portalAddress", "Address of the portal listener", "Where the edge reaches the portal on port 9446.", "192.0.2.11")}
            {field("vault-portal-host", "portalHost", "Name of the portal listener", "The DNS name on its certificate.", "vault-portal.example.org")}
            {field("vault-trust-secret", "edgeClientTrustSecret", "Edge client CA Secret", "Its name in the namespace pc-platform of the seed cluster.", "vault-edge-client-ca")}
            {field("vault-bundle", "tlsSecret", "Name for the edge bundle", "A new Secret that the enrollment makes. Do not create it yourself.")}
            <div className="grid content-start gap-1.5">
              <Label htmlFor="vault-tls">Public certificate</Label>
              <select id="vault-tls" className="h-9 min-w-0 rounded-md border bg-background px-3 text-sm" value={f.tlsMode} onChange={(e) => onChange({ ...f, tlsMode: e.target.value as VaultForm["tlsMode"] })}>
                <option value="upload">I upload it here</option>
                <option value="acme-dns-cloudflare">Let&apos;s Encrypt over Cloudflare DNS</option>
                <option value="">A Secret I keep in the cluster</option>
              </select>
              <p className="text-xs text-muted-foreground">For the Vault name, from a public CA. Send it after the namespace is prepared.</p>
            </div>
            {f.tlsMode === "acme-dns-cloudflare" ? field("vault-email", "acmeEmail", "Contact email", "For the account at Let's Encrypt.", "ops@example.org") : null}
            {f.tlsMode === "" ? field("vault-public-secret", "publicCertificateSecret", "Certificate Secret", "Its name in the namespace vault of the platform cluster.", "vault-public-tls") : null}
          </div>
        </fieldset>
      ) : null}
    </div>
  )
}

type Project = { id: string; name: string; status?: string; organizationId?: string; services?: { serviceId?: string }[] }

function Attach({ installation, providerId, disabled, onAttach }: { installation: Installation; providerId: string; disabled: boolean; onAttach: (p: Project) => void }) {
  const { data: me } = useAdminMe()
  const canRead = hasPermission(me?.permissions, "admin:project:read"), canUpdate = hasPermission(me?.permissions, "admin:project:update")
  const list = useAdminList<Project>("/admin/project", canRead)
  const [id, setId] = useState("")
  const has = (p: Project, service: string) => !!p.services?.some((s) => s.serviceId === service)
  const here = (list.data?.data ?? []).filter((p) => p.status === "ENABLED" && has(p, installation.serviceId))
  const open = here.filter((p) => !has(p, providerId))
  const project = open.find((p) => p.id === id)
  return (
    <div className="grid min-w-0 gap-3">
      <H3>Projects</H3>
      <p className="text-sm">A project gets this Vault only when you attach it. An administrator of the project then enables it there.</p>
      {!canRead || !canUpdate ? <p className="text-sm">Attaching needs the permissions admin:project:read and admin:project:update.</p> : (
        <>
          <ErrorNote title="The projects could not be read" error={list.error} />
          <p className="text-sm">{here.length - open.length} of {here.length} projects of this location have it.</p>
          <TypedStep phrase={`ATTACH ${installation.id}`} action="Attach to the project" disabled={disabled || !project} onGo={() => { onAttach(project!); setId("") }}>
            <div className="grid gap-1.5">
              <Label htmlFor="vault-project">Project</Label>
              <select id="vault-project" className="h-9 min-w-0 max-w-full rounded-md border bg-background px-3 text-sm" value={project ? id : ""} disabled={disabled} onChange={(e) => setId(e.target.value)}>
                <option value="">{open.length ? "Choose a project" : "No project to attach"}</option>
                {open.map((p) => <option key={p.id} value={p.id}>{p.name} ({p.id})</option>)}
              </select>
            </div>
          </TypedStep>
        </>
      )}
    </div>
  )
}

// held: why no step may start now, as a run that is going on. A step reads the settings again, so it also waits for a save.
export function VaultSettings({ installation, canManage, held }: { installation: Installation; canManage: boolean; held?: string }) {
  const id = installation.id, path = `/admin/platform/installations/${id}/vault`
  const qc = useQueryClient()
  const installedBom = installation.status.bom?.sha256 ?? ""
  const bom = useQuery({ queryKey: ["platform-bom", installedBom], queryFn: () => apiFetch<BOM>(`/admin/platform/bom?sha256=${installedBom}`), enabled: !!installedBom, retry: false, staleTime: 300_000 })
  const recorded = !!installation.status.vault, chart = vaultChart(bom.data)
  const statusKey = [...PLATFORM_KEY, "vault", id]
  const status = useQuery({
    queryKey: statusKey, queryFn: ({ signal }) => apiFetch<VaultSiteStatus>(path, { signal }), enabled: recorded || !!chart, retry: false,
    refetchInterval: (q) => (q.state.data?.backup?.running ? 3000 : q.state.data?.phase === "recovery" ? REPEAT_MS : 60_000), // the age of the backup follows the clock
  })
  const [form, setForm] = useState(emptyVaultForm)
  const [shown, setShown] = useState(false) // the problems of the form, after the first try
  const [busy, setBusy] = useState("")
  const [failure, setFailure] = useState<{ title: string; error: unknown }>()
  const [unsure, setUnsure] = useState(false) // a write or a download may have happened: the status is read first
  const [note, setNote] = useState("")
  const [progress, setProgress] = useState<VaultProgress>()
  // Below the key of the status, so that a new read of it reads these too.
  const voters = useQuery({
    queryKey: [...statusKey, "voters"], queryFn: ({ signal }) => apiFetch<{ voters: VaultVoter[] }>(`${path}/voters`, { signal }), retry: false,
    enabled: !!status.data?.backup && installation.spec.vault?.replicas === 3, refetchInterval: busy ? REPEAT_MS : 60_000,
  })
  const recovery = useQuery({
    queryKey: [...statusKey, "recovery"], queryFn: ({ signal }) => apiFetch<VaultRecoveryView>(`${path}/recovery`, { signal }), retry: false,
    enabled: canManage && !!status.data?.backup, refetchInterval: (q) => (q.state.data?.phase ? REPEAT_MS : 60_000),
  })
  const going = useRef(false), wake = useRef(() => {})
  const halt = () => { going.current = false; wake.current() }
  useEffect(() => halt, [])

  const refresh = async () => {
    await Promise.all([statusKey, [...PLATFORM_KEY, "installations"]].map((queryKey) => qc.invalidateQueries({ queryKey })))
    return !qc.getQueryState(statusKey)?.error
  }
  // act runs one step and says whether it was confirmed. What it says stays until the next one; after a failure nothing
  // starts before a new read.
  const act = async (title: string, step: () => Promise<string>) => {
    let done = false
    setBusy(title); setFailure(undefined); setNote("")
    try {
      setNote(await step())
      done = true
      if (!(await refresh())) setUnsure(true)
    } catch (error) {
      setFailure({ title: `${title}: not confirmed`, error })
      setUnsure(true)
    }
    setProgress(undefined)
    setBusy("")
    return done
  }
  const post = <T,>(step: string, body?: object) => apiFetch<T>(`${path}/${step}`, { method: "POST", ...(body ? { body } : {}) })
  // drive repeats a step that goes as far as it can now, until it waits for nothing, reaches a phase of ends, or is stopped.
  const drive = async (step: () => Promise<VaultProgress>, ...ends: string[]) => {
    going.current = true
    for (;;) {
      const p = await step()
      setProgress(p)
      if (!p.waiting || ends.includes(p.phase) || !going.current) return p
      await new Promise<void>((done) => {
        const timer = setTimeout(done, REPEAT_MS)
        wake.current = () => { clearTimeout(timer); done() }
      })
      if (!going.current) return p
    }
  }
  const put = async (title: string, what: string, body: object) => {
    const done = await act(title, async () => {
      await apiFetch(`/admin/platform/installations/${id}/${what}`, { method: "PUT", body })
      return "Stored for the public Vault certificate."
    })
    if (!done) throw new Error("not confirmed") // the input keeps what was typed
  }

  const providerId = status.data?.providerId ?? installation.status.providers?.vault
  const pricing = providerId ? <div className="text-sm"><VaultPricing key={providerId} providerId={providerId} canManage={canManage && !held} metering={status.data?.metering} /></div> : null
  if (!recorded && bom.isLoading) return <p role="status" className="text-sm">Reading what the release has…</p>
  if (!recorded && !bom.data) return <ErrorNote title="The contents of the installed release could not be read" error={bom.error} />
  const missing = recorded ? [] : vaultMissing(installation, bom.data)
  if (missing.length) {
    return (
      <div className="grid gap-2 text-sm">
        <p>Managed Vault cannot start here yet:</p>
        <ul aria-label="What Managed Vault needs" className="list-disc pl-5">{missing.map((m) => <li key={m}>{m}</li>)}</ul>
        <Guide page="managed-vault.md">Managed Vault operator guide</Guide>
      </div>
    )
  }
  if (!status.data) return status.error ? <div className="grid gap-4"><ErrorNote title="The Vault status could not be read" error={status.error} />{pricing}</div> : <p role="status" className="text-sm">Reading the Vault status…</p>

  const s = status.data, phase = s.phase, b = s.backup, kit = s.custody, spec = installation.spec.vault, onboarding = installation.status.vault?.onboarding
  const three = phase === "not_prepared" ? form.replicas === "3" : phase === "joining_voters" || spec?.replicas === 3 || onboarding?.replicas === 3 || !!s.workload?.haStage
  const steps = phase !== "recovery" // an open case has its own steps, and the others would be refused
  const view = recovery.data
  // Only the status is polled. When it is of another record than the one on the page, a step could reach a Vault that is not shown.
  const moved = s.rev !== installation.rev || (s.operation ?? "") !== (onboarding?.operation ?? "")
  const off = !canManage || !!held || !!busy || unsure || moved || !!status.error
  const native = installation.status.vault?.native, enrolled = !!native?.deploymentUid
  const cert = installation.certificates?.vault

  const issue = (e: React.FormEvent<HTMLFormElement>, replace: boolean) => {
    e.preventDefault()
    if (off) return
    const el = e.currentTarget, data = new FormData(el)
    void act("Recovery kit", async () => {
      const resp = await apiFetch<Response>(`${path}/custody`, { method: "POST", raw: true, body: {
        recipient: await (data.get("recipient") as File).text(), fingerprint: String(data.get("fingerprint")), ...(replace ? { confirm: String(data.get("confirm")).trim() } : {}),
      } })
      saveFile(await resp.blob(), `vault-recovery-kit-${id}.pgp`)
      el.reset()
      return "Recovery kit downloaded. Open it outside the site and send its challenge within 24 hours."
    })
  }
  const kitForm = (replace: boolean) => (
    <form className="grid min-w-0 gap-3" aria-label={replace ? "Replace the recovery kit" : "Download the recovery kit"} onSubmit={(e) => issue(e, replace)}>
      <div className="grid gap-4 sm:grid-cols-2">
        <Label className="grid min-w-0 content-start gap-1.5">Your OpenPGP public key (armored file)<Input name="recipient" type="file" accept=".asc,.gpg,.pgp,.txt" required disabled={off} /></Label>
        <Label className="grid min-w-0 content-start gap-1.5">Its full fingerprint<Input name="fingerprint" className="font-mono" autoComplete="off" spellCheck={false} required disabled={off} /></Label>
      </div>
      {replace ? <Label className="grid min-w-0 gap-1.5 leading-snug font-normal wrap-anywhere"><span>Type <span className="font-mono">REPLACE RECOVERY KIT {id}</span> to confirm</span>
        <Input name="confirm" className="font-mono" autoComplete="off" required pattern={`\\s*REPLACE RECOVERY KIT ${id}\\s*`} title="The phrase above, exactly" disabled={off} /></Label> : null}
      <div><Button type="submit" variant={replace ? "outline" : "default"} disabled={off}>{replace ? "Replace the recovery kit" : "Download the recovery kit"}</Button></div>
    </form>
  )

  return (
    // The key: a phrase or a file for one onboarding is gone when another one took its place.
    <section key={s.operation} aria-label="Managed Vault" className="grid min-w-0 grid-cols-1 gap-5">
      <Alert role="note">
        <AlertTitle>{three ? "Three voters, one recovery kit" : "One voter, one recovery kit"}</AlertTitle>
        <AlertDescription>
          {three ? <p>One of the three may be down. Vault still needs the internal object store and the portal, which each run on one machine. <Guide page="managed-vault.md#three-voters">What three voters protect against</Guide></p>
            : <p>There is no failover: a restart of the voter interrupts Vault for every customer.</p>}
          <p>Only the recovery kit opens the backups. Keep it outside this site and apart from them: without it their data is lost for good.</p>
        </AlertDescription>
      </Alert>
      {held ? <p className="text-sm">{held}</p> : null}
      <ErrorNote title="The Vault status could not be refreshed" error={status.error} />

      <Rows label="Vault status" rows={[
        ["State", <span key="s">{PHASE_LABEL[phase] ?? phase}</span>],
        ["Next", s.next],
        ["Recovery", s.recovery && <>{PHASE_LABEL[s.recovery] ? `${PHASE_LABEL[s.recovery]}: ` : ""}<span className="font-mono">{s.recovery}</span></>],
        ["Name", spec?.host && <span className="font-mono">{spec.host}, {spec.address}</span>],
        ["Installed chart", chart && <span className="font-mono">{chart}</span>],
        ["Voters", phase === "not_prepared" ? "" : three ? `3${phase === "joining_voters" ? `, ${s.workload?.haStage === "join-one" ? 2 : 1} recorded` : ""}` : "1"],
        ["Operation", s.operation && <span className="font-mono">{s.operation}</span>],
        ["Cluster", s.workload?.clusterId && <span className="font-mono">{s.workload.clusterId}</span>],
        ["Seal", s.sealId && <span className="font-mono">{s.sealId}</span>],
        ["Disk", s.workload?.volumeHandle && <span className="font-mono">{s.workload.volumeHandle}</span>],
        ["Workload edge", spec?.native && voterRuns(phase) && (enrolled ? `Enrolled with ${native!.tlsSecret}${native!.ui ? ", with the browser console" : ""}` : "Not enrolled")],
      ]} />

      {busy ? (
        <div role="status" className="grid gap-2 border p-3 text-sm">
          <p>{busy}: {progress ? `${PHASE_LABEL[progress.phase] ?? progress.phase}. ${progress.waiting ?? ""}` : "working…"}</p>
          {progress ? <div><Button variant="outline" size="sm" onClick={halt}>Stop looking</Button> <span className="text-muted-foreground">The step can go on later.</span></div> : null}
        </div>
      ) : note ? <p role="status" className="border p-3 text-sm wrap-anywhere">{note}</p> : null}
      <ErrorNote title={failure?.title ?? ""} error={failure?.error} />
      {unsure || moved || status.error ? (
        <div className="flex flex-wrap items-center gap-3 text-sm">
          <Button variant="outline" disabled={!!busy} onClick={() => void refresh().then((ok) => setUnsure(!ok))}>Read the status again</Button>
          {unsure ? <span>The step may have been done. Read the status before the next one.</span>
            : moved && !busy ? <span>The installation was changed elsewhere. Read the status before the next step.</span> : null}
        </div>
      ) : null}

      {phase === "recovery" ? (
        <Alert variant="destructive">
          <AlertTitle>A recovery case keeps this Vault closed</AlertTitle>
          <AlertDescription>
            <p>Customers have no access while the case is open: no project of this location can read or change a secret or use a key.</p>
            <Guide page="managed-vault-recovery-fence.md#restore-a-snapshot-on-a-new-disk">Recovery procedure</Guide>
          </AlertDescription>
        </Alert>
      ) : null}
      {phase === "recovery" && view ? (
        <OpenCase id={id} view={view} fenced={s.recovery === "recovery_fenced"} disabled={off || !!recovery.error || !view.caseId}
          // It stops where the restore or the backup goes on without it, and where nothing was sent: the operator starts those again.
          onContinue={() => void act("Continue the recovery", async () => {
            const p = await drive(() => post<VaultProgress>("recovery/continue", { caseId: view.caseId }), "finished", "target_ready", "taking_backup", "restore_stopped", "restore_uncertain")
            return p.waiting ?? (p.phase === "finished" ? "The recovery is finished. Vault is open again." : `${PHASE_LABEL[p.phase] ?? p.phase}. Continue again.`)
          })}
          onAbandon={(body) => void act("Abandon the recovery", async () => {
            const p = await drive(() => post<VaultProgress>("recovery/abandon", { caseId: view.caseId, confirm: `ABANDON RECOVERY OF VAULT ${id}`, ...body }), "finished")
            return p.waiting ?? "The case is abandoned. Vault is open again with all its data."
          })} />
      ) : null}

      {phase === "not_prepared" ? (
        <div className="grid min-w-0 gap-4">
          <H3>Prepare a new Vault</H3>
          <p className="text-sm">This makes the private namespace only. From here until the voter runs, no settings are saved and no Apply starts.</p>
          <TypedStep phrase={`PREPARE FRESH VAULT ${id}`} action="Prepare the namespace" disabled={off || (shown && vaultProblems(form, installation).length > 0)} onGo={() => {
            setShown(true)
            if (vaultProblems(form, installation).length) return false
            void act("Prepare the namespace", async () => {
              await post("prepare", { rev: s.rev, confirm: `PREPARE FRESH VAULT ${id}`, vault: vaultFormToSpec(form, id) })
              return "The namespace is prepared."
            })
          }}>
            <SetupFields value={form} onChange={setForm} installation={installation} shown={shown} readOnly={off} />
          </TypedStep>
        </div>
      ) : null}

      {steps && spec?.tls && (phase === "namespace_prepared" || voterRuns(phase)) ? (
        <div className="grid min-w-0 gap-3">
          <H3>Public certificate</H3>
          {spec.tls.mode === "upload" ? (
            <>
              <p className="text-sm">{cert ? `Stored: ${cert.dnsNames.join(", ")}, valid until ${fmtDate(cert.notAfter)}.` : "No certificate is stored yet."}</p>
              <CertificateUpload id="vault" title="Upload the public certificate" readOnly={off} onCert={(certificate, privateKey) => put("Upload the public certificate", "certificates/vault", { certificate, privateKey })} />
            </>
          ) : <WriteOnlyToken id="vault" stored={installation.vaultAcme?.stored} readOnly={off} onToken={(token) => put("Save the DNS token", "store-acme-token", { provider: "cloudflare", use: "vault", token })} />}
          <p className="text-sm text-muted-foreground">
            {phase === "namespace_prepared" ? "Send it now: the disk claim is refused without it." : <>The edge serves a new one only after it is enrolled again. The source is the Secret <span className="font-mono wrap-anywhere">{managedCertificateSecret(id)}</span>.</>}
          </p>
        </div>
      ) : null}

      {steps && phase === "namespace_prepared" ? (
        <TypedStep phrase={`PREPARE RAFT CLAIM ${id}`} action="Prepare the disk claim" disabled={off || !onboarding?.namespaceUid || !s.operation} onGo={() => void act("Prepare the disk claim", async () => {
          await post("prepare-claim", { rev: s.rev, operation: s.operation, namespaceUid: onboarding!.namespaceUid, confirm: `PREPARE RAFT CLAIM ${id} ${s.operation}` })
          return "The disk claim is prepared."
        })}>
          <H3>Prepare the disk claim</H3>
        </TypedStep>
      ) : null}

      {steps && CONTINUE_PHASES.includes(phase) ? (
        <div className="grid min-w-0 gap-3">
          <H3>{three ? "Start the voters" : "Start the voter"}</H3>
          <p className="text-sm">{three ? "This starts the three voters one after the other, each on its own Proxmox host, records their disks and enrolls them." : "This starts the voter, records its disk and enrolls it."} The page repeats the step while the cluster works. You can leave the page and continue later.</p>
          <div><Button disabled={off} onClick={() => void act("Start the voter", async () => {
            const p = await drive(() => post<VaultProgress>("continue", { operation: s.operation }), "awaiting_custody", "enrolling")
            return p.waiting ?? (three ? "The three voters run and are enrolled." : "The voter runs and is enrolled.")
          })}>{phase === "raft_claim_pending" ? "Start the voter" : "Continue"}</Button></div>
          {phase === "enrolling" ? <Guide page="vault-continuity.md#first-enrollment-only">Prepare the continuity storage</Guide> : null}
        </div>
      ) : null}

      {three && b ? (
        <div className="grid min-w-0 gap-3">
          <H3>Voters</H3>
          <ErrorNote title="The voters could not be read" error={voters.error} />
          {voters.error ? null : !voters.data ? <p role="status" className="text-sm">Asking the voters…</p> : (
            <Rows label="Voters" rows={voters.data.voters.map((v) => [v.name, `${v.leader ? "Active" : "Standby"}, ${voterHealth(v)}. ${v.machine ? `Machine ${v.machine}` : "On no machine"}${v.host ? `, disk on the Proxmox host ${v.host}` : ""}.`])} />
          )}
          {steps ? (
            <>
              <p className="text-sm">After an Apply with a new Vault chart the voters keep the old one until they are restarted here. That takes a snapshot if the last one is older than an hour, then restarts one voter at a time, the active one last. Nothing happens to a voter that is current.</p>
              <div><Button variant="outline" disabled={off} onClick={() => void act("Restart the voters", async () => {
                const p = await drive(() => post<VaultProgress>("voters/restart"), "voters_current")
                return p.waiting ?? "Every voter runs the applied chart."
              })}>Restart the voters</Button></div>
            </>
          ) : null}
        </div>
      ) : null}

      {steps && phase === "awaiting_custody" ? (
        <div className="grid min-w-0 gap-3">
          <H3>Take the recovery kit</H3>
          <p className="text-sm">One file, encrypted to your OpenPGP key. Make that key outside this site and compare its full fingerprint there. After you confirm the kit, no second one can be made.</p>
          {kitForm(false)}
        </div>
      ) : null}
      {steps && phase === "awaiting_custody_answer" ? (
        <div className="grid min-w-0 gap-4">
          <H3>Confirm the recovery kit</H3>
          <form className="grid min-w-0 gap-3" aria-label="Confirm the recovery kit" onSubmit={(e) => {
            e.preventDefault()
            if (off) return
            const el = e.currentTarget, answer = String(new FormData(el).get("answer")).trim()
            el.reset()
            void act("Confirm the recovery kit", async () => { await post("custody/confirm", { answer }); return "The recovery kit is confirmed. The portal no longer has its break-glass login." })
          }}>
            <p className="text-sm">Open the file outside this site with <span className="font-mono">gpg --decrypt</span> and enter only the value of <span className="font-mono">challenge</span>{kit?.expiresAt ? `, before ${fmtDateTime(kit.expiresAt)}` : ""}.</p>
            <Label className="grid min-w-0 gap-1.5">Challenge from the kit<Input name="answer" type="password" className="font-mono" autoComplete="off" data-1p-ignore data-lpignore="true" spellCheck={false} required disabled={off} /></Label>
            <div><Button type="submit" disabled={off}>Confirm the recovery kit</Button></div>
          </form>
          <details className="text-sm"><summary className="cursor-pointer">The file is lost</summary><div className="mt-3">{kitForm(true)}</div></details>
        </div>
      ) : null}

      {steps && s.certificates ? (
        <div className="grid min-w-0 gap-3">
          <H3>Private certificates</H3>
          <p className="text-sm">{s.certificates.renewing ? "A renewal has begun and is not finished. Continue it."
            : Date.parse(s.certificates.expiresAt) < status.dataUpdatedAt ? `The certificates between the portal and the voters ended on ${fmtDate(s.certificates.expiresAt)}. The portal cannot reach Vault until they are renewed.`
              : `The certificates between the portal and the voters end on ${fmtDate(s.certificates.expiresAt)}. Vault closes for every project then. ${s.certificates.warn ? "Renew them now." : "Renew them in the 60 days before."}`}</p>
          <p className="text-sm">{three ? "This takes a snapshot if the last one is older than an hour, then restarts the private edge and one voter at a time." : "This takes a snapshot if the last one is older than an hour, then restarts the private edge and the voter. Vault does not answer for about a minute: do it in a maintenance window."}</p>
          <div><Button variant="outline" disabled={off} onClick={() => void act("Renew the certificates", async () => {
            const p = await drive(() => post<VaultProgress>("certificates/renew"), "certificates_current")
            return p.waiting ?? "The portal, the private edge and every voter have new certificates."
          })}>{s.certificates.renewing ? "Continue the renewal" : "Renew the certificates"}</Button></div>
        </div>
      ) : null}

      {b ? (
        <div className="grid min-w-0 gap-3">
          <H3>Backup and export</H3>
          <Rows label="Vault backup" rows={[
            ["Last good backup", b.lastGood ? `${fmtDateTime(b.lastGood)} (${timeAgo(b.lastGood)}), ${fmtBytes(b.lastGoodBytes ?? 0)}` : "None yet"],
            ["Data-loss window", b.lastGood && `A restore now would lose what changed in Vault since ${fmtDateTime(b.lastGood)}.`],
            ["Health", `${b.critical ? "Critical" : b.warn ? "Warning" : "Good"}${b.reason ? `: ${b.reason.replaceAll("_", " ")}` : ""}${b.running ? ", a snapshot is running" : ""}`],
            ["Copies", b.copies ? `${b.copies}${b.retentionDays ? `, kept for ${b.retentionDays} days` : ""}` : ""],
            ["Recovery kit", kit && <>{kit.confirmedAt ? `Confirmed ${fmtDateTime(kit.confirmedAt)}` : "Not confirmed"}, for <span className="font-mono">{kit.recipient}</span></>],
            ["Last export", s.lastExport ? <>{fmtDateTime(s.lastExport.completedAt)}, {fmtBytes(s.lastExport.bytes)}, SHA-256 <span className="font-mono">{s.lastExport.sha256}</span></> : "None"],
          ]} />
          {steps && kit?.confirmedAt ? (
            <>
              <div className="flex flex-wrap gap-3">
                <Button variant="outline" disabled={off || b.running} onClick={() => void act("Snapshot", async () => (await post<{ running: boolean }>("snapshot")).running ? "The snapshot is running. The status shows how it ends." : "The snapshot is verified.")}>Take a snapshot now</Button>
                <Button variant="outline" disabled={off || !b.lastGood} onClick={() => void act("Export", async () => {
                  // ponytail: the browser holds the file until it is whole. The guide has the curl command for a very large one.
                  const resp = await apiFetch<Response>(`${path}/export`, { raw: true })
                  saveFile(await resp.blob(), `vault-export-${id}-${new Date().toISOString().replace(/[-:]|\.\d+/g, "")}.tar`)
                  return "Export downloaded. Compare its SHA-256 with the last export below, and keep it away from the recovery kit."
                })}>Export the last backup</Button>
              </div>
              <p className="text-sm text-muted-foreground">The export stays sealed: only the recovery kit opens it. Copy it out of this site. A download that breaks off is worthless: delete the file.</p>
            </>
          ) : null}
        </div>
      ) : null}

      {steps && spec?.native && voterRuns(phase) ? (
        <EnrollEdge id={id} name={enrolled ? "" : native?.tlsSecret || spec.native.tlsSecret} console={native?.ui === true} disabled={off} onEnroll={(tlsSecret, ui) => void act("Enroll the workload edge", async () => {
          const resp = await apiFetch<Response>(`${path}/enroll-native`, { method: "POST", raw: true, body: { rev: s.rev, tlsSecret, confirm: `ENROLL VAULT EDGE ${id} ${tlsSecret}`, ...(ui !== (native?.ui === true) ? { ui } : {}) } })
          return resp.status === 202 ? `The bundle is made, but the edge does not serve it yet. Enroll again with the same name ${tlsSecret}.` : `The workload edge is enrolled.${ui ? " Customers can open the browser console after the next restart of the voters." : ""}`
        })} />
      ) : null}

      {phase === "withdrawn" ? (
        <div className="grid min-w-0 gap-3 text-sm">
          <H3>Out of service</H3>
          <p>No project can use its Vault. To remove the platform, do these steps before the next scheduled snapshot, within six hours:</p>
          <ol className="list-decimal pl-5">
            <li>Wait until the last good backup is from after the Vault was taken out of service. If that snapshot failed, take one now.</li>
            <li>Export the last backup, compare its SHA-256 and keep the file outside this site, apart from the recovery kit.</li>
            <li>Press <strong>Remove managed services</strong> below and approve the deletion of the data. That deletes every secret and key: only the export and the kit are left.</li>
          </ol>
          <Guide page="managed-vault.md#remove-a-platform-that-has-a-vault">Remove a platform that has a Vault</Guide>
        </div>
      ) : null}
      {phase === "ready" || phase === "withdrawn" ? (
        <TypedStep phrase={`PUBLISH ${id}`} action={phase === "ready" ? "Publish" : "Publish again"} disabled={off} onGo={() => void act("Publish", async () => {
          await post("publish", { rev: s.rev, confirm: `PUBLISH ${id}` })
          void qc.invalidateQueries({ queryKey: ["admin-list", "/admin/service"] })
          return phase === "ready" ? "Published as a private provider. No project has it yet." : "Vault is back in service for the projects that had it."
        })}>
          <H3>{phase === "ready" ? "Publish" : "Publish again"}</H3>
          <p className="text-sm">{phase === "ready" ? "This makes the provider. It is private: no project gets it by itself, and nothing is billed yet. A published Vault cannot be abandoned."
            : "This puts the Vault back into service with all its data, if the platform is to stay."}</p>
        </TypedStep>
      ) : null}

      {steps && providerId && phase !== "withdrawn" ? (
        <Attach installation={installation} providerId={providerId} disabled={off} onAttach={(p) => void act("Attach", async () => {
          await post("attach", { rev: s.rev, projectId: p.id, organizationId: p.organizationId, confirm: `ATTACH ${id} TO ${p.id}` })
          void qc.invalidateQueries({ queryKey: ["admin-list", "/admin/project"] })
          return `${p.name} can now enable Managed Vault.`
        })} />
      ) : null}
      {pricing}

      {steps && b && providerId && phase !== "withdrawn" ? (
        <details className="text-sm">
          <summary className="cursor-pointer">Take this Vault out of service</summary>
          <div className="mt-3">
            <TypedStep phrase={`WITHDRAW VAULT ${id}`} action="Take out of service" destructive disabled={off} onGo={() => void act("Take out of service", async () => {
              const { running } = await post<{ running: boolean }>("withdraw", { rev: s.rev, confirm: `WITHDRAW VAULT ${id}` })
              void qc.invalidateQueries({ queryKey: ["admin-list", "/admin/service"] })
              return running ? "The Vault is out of service, and its last snapshot is running." : "The Vault is out of service, and its last snapshot is verified."
            })}>
              <p><strong>No project can use its Vault from then on.</strong> Do this only before the platform is removed. The requests that run may end, and a last snapshot is taken for the export. The data stays, and you can publish the Vault again.</p>
            </TypedStep>
          </div>
        </details>
      ) : null}
      {recovery.error ? <ErrorNote title="The recovery could not be read" error={recovery.error} /> : view ? (
        <div className="grid min-w-0 gap-3">
          {view.last || view.review.length ? <><H3>Last recovery</H3><Rows label="Last recovery" rows={[
            ["Outcome", view.last && (view.last.abandoned ? "Abandoned. Nothing was lost." : `Restored the snapshot of ${fmtDateTime(view.last.snapshot)}. What was written after it was lost.`)],
            ["Closed", view.last && `From ${fmtDateTime(view.last.closedAt)} to ${fmtDateTime(view.last.openedAt)}`],
            ["Projects in review", view.review.length > 0 && <>{view.review.map((p) => <Link key={p} className={`${LINK} mr-2 font-mono`} to={`/clients/projects/${p}`}>{p}</Link>)}Their Vault stays closed, because nothing proves that its access and data are the current ones. <Guide page="managed-vault-recovery-fence.md#what-a-project-finds-after-a-restore">What a project finds after a restore</Guide></>],
          ]} /></> : null}
          {kit?.confirmedAt ? (
            <details className="text-sm">
              <summary className="cursor-pointer">{phase === "recovery" ? "The case was replaced with vault-continuity" : "Restore a snapshot"}</summary>
              <div className="mt-3">
                <BeginCase id={id} view={view} disabled={off} onOpen={(body) => void act("Open the recovery case", async () => {
                  const p = await post<VaultProgress>("recovery", { rev: s.rev, confirm: `RESTORE VAULT ${id} FROM ${body.snapshot}`, ...body })
                  return p.waiting ?? "Vault is closed for every project. Continue the case to stop the old voter."
                })} />
              </div>
            </details>
          ) : null}
        </div>
      ) : null}

      {steps && s.operation && !providerId ? (
        <details className="text-sm" open={phase === "abandoning" || undefined}>
          <summary className="cursor-pointer">Abandon this Vault</summary>
          <div className="mt-3">
            <TypedStep phrase={`ABANDON VAULT ${id}`} action="Abandon this Vault" destructive disabled={off} onGo={() => void act("Abandon this Vault", async () => {
              const p = await drive(() => post<VaultProgress>("abandon", { rev: s.rev, confirm: `ABANDON VAULT ${id}` }), "abandoned")
              return p.waiting ?? "The Vault is abandoned. A new one can be prepared."
            })}>
              <p><strong>This deletes the Vault with {three ? "its three disks" : "its disk"}.</strong> It is possible only before the publication and touches nothing that this onboarding did not make.</p>
            </TypedStep>
          </div>
        </details>
      ) : null}
      <Guide page="managed-vault.md">Managed Vault operator guide</Guide>
    </section>
  )
}

function EnrollEdge({ id, name: first, console: current, disabled, onEnroll }: { id: string; name: string; console: boolean; disabled: boolean; onEnroll: (name: string, ui: boolean) => void }) {
  const [typed, setTyped] = useState<string>()
  const [chosen, setChosen] = useState<boolean>()
  const ui = chosen ?? current
  const name = (typed ?? first).trim()
  return (
    <TypedStep phrase={`ENROLL VAULT EDGE ${id}`} action={first ? "Enroll the workload edge" : "Renew the workload edge"} disabled={disabled || !secretNameOK(name)} onGo={() => { onEnroll(name, ui); setTyped(undefined); setChosen(undefined) }}>
      <H3>Workload edge</H3>
      <p className="text-sm">{first ? "Applications can sign in once the edge is enrolled. The public certificate and the edge client CA must be there." : "To serve a renewed certificate, enroll with a new bundle name. Application requests pause until it is confirmed."}</p>
      <Field id="vault-enroll-bundle" label="Name for the edge bundle" problems={[]} readOnly={disabled} value={typed ?? first} onChange={setTyped} />
      <span className="flex items-start gap-2">
        <Checkbox id="vault-enroll-ui" className="mt-0.5" checked={ui} disabled={disabled} onCheckedChange={(on) => setChosen(on === true)} />
        <Label htmlFor="vault-enroll-ui" className="leading-snug font-normal">Serve the browser console of OpenBao. It needs the sign-in with OIDC, a new bundle name and then a restart of the voters.</Label>
      </span>
    </TypedStep>
  )
}

// What the operator knows of the site. Not ticked means: it was put back from a copy, or nobody knows.
const NOT_KNOWN = { portalUntouched: false, journalUntouched: false }
function Untouched({ value, disabled, onChange }: { value: typeof NOT_KNOWN; disabled: boolean; onChange: (v: typeof NOT_KNOWN) => void }) {
  const id = useId()
  return ([["portalUntouched", "The portal database was not put back from a copy since Vault last served."], ["journalUntouched", "The backup bucket of Vault was not put back from a copy since then."]] as const).map(([key, label]) => (
    <span key={key} className="flex items-start gap-2">
      <Checkbox id={id + key} className="mt-0.5" checked={value[key]} disabled={disabled} onCheckedChange={(on) => onChange({ ...value, [key]: on === true })} />
      <Label htmlFor={id + key} className="leading-snug font-normal">{label}</Label>
    </span>
  ))
}

function BeginCase({ id, view, disabled, onOpen }: { id: string; view: VaultRecoveryView; disabled: boolean; onOpen: (body: { snapshot: string; kitChallenge: string } & typeof NOT_KNOWN) => void }) {
  const kit = useRef<HTMLInputElement>(null) // not in a state: the value leaves the page with the request
  const [chosen, setChosen] = useState("")
  const [known, setKnown] = useState(NOT_KNOWN)
  const snapshot = view.snapshots.find((x) => x.takenAt === chosen)?.takenAt
  return (
    <TypedStep phrase={`RESTORE VAULT ${id} FROM ${snapshot ?? "…"}`} action="Close Vault and open the case" destructive disabled={disabled || !snapshot} onGo={() => {
      const kitChallenge = kit.current?.value.trim()
      if (!snapshot || !kitChallenge) return false
      kit.current!.value = ""
      onOpen({ snapshot, kitChallenge, ...known })
    }}>
      <p><strong>This closes Vault for every project of this location</strong> ({view.projects.length} with a Vault now). Customers have no access while the case is open. What was written after the snapshot is lost, and every application login ends. The snapshot goes to a new disk; the old one stays.</p>
      {view.phase ? <p>Use this only after you replaced the open case with vault-continuity.</p> : null}
      <div className="grid gap-1.5">
        <Label htmlFor="vault-snapshot">Snapshot</Label>
        <select id="vault-snapshot" className="h-9 min-w-0 max-w-full rounded-md border bg-background px-3 text-sm" value={snapshot ?? ""} disabled={disabled} onChange={(e) => setChosen(e.target.value)}>
          <option value="">{view.snapshots.length ? "Choose a snapshot" : "No verified snapshot"}</option>
          {view.snapshots.map((x) => <option key={x.takenAt} value={x.takenAt}>{fmtDateTime(x.takenAt)} ({timeAgo(x.takenAt)}), {fmtBytes(x.bytes)}</option>)}
        </select>
      </div>
      <Label className="grid min-w-0 gap-1.5"><span>Challenge from the recovery kit, opened outside this site</span>
        <Input ref={kit} type="password" className="font-mono" autoComplete="off" data-1p-ignore data-lpignore="true" spellCheck={false} required disabled={disabled} /></Label>
      <p>Tick only what you know. Without the first one every project stays closed after the restore until it is reviewed.</p>
      <Untouched value={known} disabled={disabled} onChange={setKnown} />
    </TypedStep>
  )
}

function OpenCase({ id, view, fenced, disabled, onContinue, onAbandon }: {
  id: string; view: VaultRecoveryView; fenced: boolean; disabled: boolean; onContinue: () => void; onAbandon: (body: typeof NOT_KNOWN) => void
}) {
  const [known, setKnown] = useState(NOT_KNOWN)
  return (
    <div className="grid min-w-0 gap-3">
      <H3>Recovery case</H3>
      <Rows label="Recovery case" rows={[
        ["Step", PHASE_LABEL[view.phase] ?? view.phase],
        ["Now", view.waiting],
        ["Case", view.caseId && <span className="font-mono">{view.caseId}</span>],
        ["Snapshot", view.selected && `${fmtDateTime(view.selected.takenAt)}, ${fmtBytes(view.selected.bytes)}`],
        ["Vault closed since", view.closedAt && fmtDateTime(view.closedAt)],
        ["Lost by the restore", view.selected && view.closedAt && `What was written from ${fmtDateTime(view.selected.takenAt)} to ${fmtDateTime(view.closedAt)}`],
        ["Projects without access", String(view.projects.length)],
      ]} />
      <p className="text-sm">{fenced ? "The first Continue stops the old voter. After that only the restore is left. " : ""}The page repeats the step while the cluster works. You can leave the page and continue later.</p>
      <div><Button disabled={disabled} onClick={onContinue}>Continue the recovery</Button></div>
      {fenced ? (
        <details className="text-sm">
          <summary className="cursor-pointer">Abandon the recovery</summary>
          <div className="mt-3">
            <TypedStep phrase={`ABANDON RECOVERY OF VAULT ${id}`} action="Abandon the recovery" disabled={disabled || !known.portalUntouched || !known.journalUntouched} onGo={() => onAbandon(known)}>
              <p>This opens Vault again without a restore, as long as the old voter still runs. Nothing is lost. Both must be true; else continue the recovery.</p>
              <Untouched value={known} disabled={disabled} onChange={setKnown} />
            </TypedStep>
          </div>
        </details>
      ) : null}
    </div>
  )
}
