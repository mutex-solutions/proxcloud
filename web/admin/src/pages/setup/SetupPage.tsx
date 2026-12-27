// SetupPage — /setup (and /onboarding): a new install from an empty portal to its first tenant, one tab per step.
// The state of every step comes from GET /admin/setup/status (docs/api.md "Platform setup"); the page shows the
// database answer at once and the live one (the cluster asked too) when it arrives. Before a provider is saved there
// is no stored state: the Connect step keeps its form in page state and shows the rows of the connection test.
import { useState } from "react"
import { Link, useSearchParams } from "react-router-dom"
import { keepPreviousData, useMutation, useQuery } from "@tanstack/react-query"
import { toast } from "sonner"
import { PageHeader } from "@/components/layout/PageHeader"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Skeleton } from "@/components/ui/skeleton"
import { Switch } from "@/components/ui/switch"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { apiFetch } from "@/lib/api"
import { useAdminList, useTabParam } from "@/lib/hooks"
import { cn } from "@/lib/utils"
import { ProxmoxProviderForm } from "@/pages/system/proxmoxProvider"
import {
  authBody,
  emptyProxmoxForm,
  proxmoxFormFromService,
  proxmoxFormToBody,
  proxmoxFormValid,
  saveProvider,
  type ProxmoxFormState,
} from "@/pages/system/proxmoxForm"
import type { CloudProvider } from "@/pages/system/CloudProvidersPage"
import { CheckRows, CopyBlock, ErrorNote, LINK, StepCard } from "./common"
import {
  SETUP_STEPS,
  errMsg,
  fetchText,
  stateView,
  useInvalidateSetup,
  useSetupStatus,
  type PVEAuthResult,
  type SetupStep,
} from "./shared"
import { NetworkStep, StorageStep } from "./NetworkStorage"
import { TemplatesStep } from "./TemplatesStep"
import { CatalogStep, GoLiveStep, ManagedStep } from "./CatalogGoLive"

const DEFAULT_TOKEN_ID = "proxcloud@pve!platform"

// ── Step 1: Prepare Proxmox ───────────────────────────────────────────────────

function PrepareStep() {
  const [tokenId, setTokenId] = useState(DEFAULT_TOKEN_ID)
  const [gpu, setGpu] = useState(false)
  const [importStorage, setImportStorage] = useState("")
  const qs = new URLSearchParams({ tokenId: tokenId.trim() || DEFAULT_TOKEN_ID, gpu: String(gpu) })
  if (importStorage.trim()) qs.set("importStorage", importStorage.trim())
  const script = useQuery({
    queryKey: ["setup-script", qs.toString()],
    queryFn: () => fetchText(`/admin/setup/proxmox-script?${qs}`),
    placeholderData: keepPreviousData,
    retry: false,
  })
  return (
    <StepCard
      n={1}
      title="Prepare Proxmox"
      description="Done by hand on one Proxmox node: the portal holds no root credential and asks for none. The Connect step shows whether it worked."
    >
      <div className="grid gap-4 sm:grid-cols-3">
        <div className="grid gap-2">
          <Label htmlFor="setup-token-id">API token ID</Label>
          <Input id="setup-token-id" className="font-mono" value={tokenId} onChange={(e) => setTokenId(e.target.value)} autoComplete="off" />
        </div>
        <div className="grid gap-2">
          <Label htmlFor="setup-import-store">Import store (optional)</Label>
          <Input id="setup-import-store" className="font-mono" value={importStorage} onChange={(e) => setImportStorage(e.target.value)} placeholder="nas-templates" autoComplete="off" />
        </div>
        <div className="flex items-center justify-between gap-3 border p-3">
          <Label htmlFor="setup-gpu" className="text-sm">The cluster has GPUs to map</Label>
          <Switch id="setup-gpu" checked={gpu} onCheckedChange={setGpu} />
        </div>
      </div>
      <p className="text-sm text-muted-foreground">
        Run this as root on one node (the cluster shares it). It creates the role, the pools <code>pc-templates</code> and{" "}
        <code>proxcloud-system</code>, the user, its token and the ACLs on both, and can be run again. The token secret is
        printed once: keep it for the next step. The last lines print what the token holds and the certificate fingerprint.
      </p>
      {script.isLoading ? <Skeleton className="h-40" /> : null}
      <ErrorNote title="The script could not be generated" error={script.error} />
      {script.data && !script.error ? <CopyBlock text={script.data} label="setup script" /> : null}
      <div className="grid gap-1 text-sm">
        <p className="font-medium">Then turn on both firewalls in the Proxmox UI (the script does not change traffic):</p>
        <ul className="list-disc pl-5 text-muted-foreground">
          <li>Datacenter → Firewall → Options → Firewall: Yes</li>
          <li>Each node → Firewall → Options → nftables: Yes (running guests pick it up when they restart)</li>
        </ul>
      </div>
      <ESXiSource tokenId={tokenId.trim() || DEFAULT_TOKEN_ID} />
    </StepCard>
  )
}

function ESXiSource({ tokenId }: { tokenId: string }) {
  const [storage, setStorage] = useState("")
  const [host, setHost] = useState("")
  const [username, setUsername] = useState("")
  const [skip, setSkip] = useState(false)
  const query = new URLSearchParams({ tokenId, storage, host, username, skipCertVerification: String(skip) }).toString()
  const script = useMutation({
    mutationFn: ({ params, disconnect }: { params: string; disconnect: boolean }) =>
      fetchText(`/admin/setup/esxi-script?${params}&disconnect=${disconnect}`),
  })
  const disabled = !storage || !host || !username || script.isPending
  return (
    <details className="min-w-0 border-t pt-4">
      <summary className="cursor-pointer text-sm font-medium">ESXi import source (optional)</summary>
      <div className="mt-3 grid grid-cols-1 gap-3">
        <p className="text-sm text-muted-foreground">
          Connect only a host you trust. Imports through vCenter can be much slower. Use the API token ID above and a new storage ID, not the image import store.
          Run the script as root on one Proxmox node. Enter the VMware password only at the node prompt.
        </p>
        <div className="grid gap-4 sm:grid-cols-3">
          <div className="grid gap-2">
            <Label htmlFor="esxi-storage">ESXi storage ID</Label>
            <Input id="esxi-storage" value={storage} onChange={(e) => setStorage(e.target.value)} autoComplete="off" />
          </div>
          <div className="grid gap-2">
            <Label htmlFor="esxi-host">ESXi host</Label>
            <Input id="esxi-host" value={host} onChange={(e) => setHost(e.target.value)} autoComplete="off" />
          </div>
          <div className="grid gap-2">
            <Label htmlFor="esxi-username">VMware user</Label>
            <Input id="esxi-username" value={username} onChange={(e) => setUsername(e.target.value)} autoComplete="off" />
          </div>
        </div>
        <div className="flex flex-wrap items-center gap-3">
          <Switch id="esxi-skip" checked={skip} onCheckedChange={setSkip} />
          <Label htmlFor="esxi-skip">Skip certificate verification</Label>
          <span className="text-sm text-muted-foreground">Only enable on fully trusted networks.</span>
        </div>
        <p className="text-sm text-muted-foreground">After all imports finish, run disconnect on the import node. Type the storage ID to remove the source and its permissions, not the VMware disks.</p>
        <div className="flex flex-wrap gap-3">
          <Button disabled={disabled} onClick={() => script.mutate({ params: query, disconnect: false })}>Generate connect script</Button>
          <Button variant="outline" disabled={disabled} onClick={() => script.mutate({ params: query, disconnect: true })}>Generate disconnect script</Button>
        </div>
        {script.variables?.params === query ? <>
          <ErrorNote title="The ESXi script could not be generated" error={script.error} />
          {script.data ? <CopyBlock text={script.data} label="ESXi script" /> : null}
        </> : null}
      </div>
    </details>
  )
}

// ── Step 2: Connect ───────────────────────────────────────────────────────────

function NewProvider({ adding, existing, onCreated }: { adding: boolean; existing?: CloudProvider; onCreated: (id: string) => void }) {
  const [form, setForm] = useState<ProxmoxFormState>({
    ...emptyProxmoxForm, name: adding ? "" : "Proxmox", region: adding ? "" : emptyProxmoxForm.region, tokenId: DEFAULT_TOKEN_ID,
  })
  const first = existing && proxmoxFormFromService(existing)
  const connection = authBody(form)
  const test = useMutation({
    mutationFn: (body: typeof connection) => apiFetch<PVEAuthResult>("/admin/service/proxmox/auth?checks=all", { method: "POST", body }),
  })
  const create = useMutation({
    mutationFn: () => {
      const body = proxmoxFormToBody(form)
      return saveProvider<{ id: string }>("/admin/service", { method: "POST", body: { ...body, config: { ...body.config, attachToNewProjects: false } } })
    },
    onSuccess: (svc) => {
      toast.success("Provider saved")
      if (svc?.id) onCreated(svc.id)
    },
    onError: (e) => toast.error(errMsg(e)),
  })
  const current = JSON.stringify(test.variables) === JSON.stringify(connection)
  const result = current ? test.data : undefined
  const checks = result?.checks
  const failed = checks?.some((c) => c.status === "fail")
  const fp = result?.presentedFingerprint
  return (
    <>
      {adding ? (
        <div className="grid gap-2 text-sm">
          <p>Keep machines at one site in one cluster. You cannot merge two regions later.</p>
          {first && existing && /^(default|pve)$/i.test(first.displayName || first.region) ? (
            <Link to={`/system/cloud-providers/${existing.id}`} target="_blank" rel="noopener" className={LINK}>Name the first location ({first.name}) so customers can tell them apart</Link>
          ) : null}
        </div>
      ) : null}
      <ProxmoxProviderForm form={form} setForm={setForm} setup />
      <div className="flex flex-wrap items-center gap-3">
        <Button variant="outline" onClick={() => test.mutate(connection)} disabled={test.isPending || !proxmoxFormValid(form)}>
          {test.isPending ? "Checking…" : test.data ? "Re-check" : "Run the checks"}
        </Button>
        <Button onClick={() => {
          const nodes = result?.nodes?.length ?? 0
          if (adding && nodes <= 1) {
            const reason = nodes === 1 ? "This cluster has one node." : "The node count is unknown."
            if (!window.confirm(`${reason} Create a separate region that cannot be merged later?`)) return
          }
          create.mutate()
        }} disabled={create.isPending || (adding && test.isPending) || !proxmoxFormValid(form)}>
          {create.isPending ? "Saving…" : "Save provider"}
        </Button>
        {failed ? <span className="text-sm text-muted-foreground">A check failed: the provider can be saved, but this step stays open until it passes.</span> : null}
      </div>
      <ErrorNote title="The connection test did not run" error={current && test.error} />
      <CheckRows checks={checks} />
      {fp ? (
        <Alert>
          <AlertTitle>The server presented this certificate</AlertTitle>
          <AlertDescription>
            <p className="font-mono text-xs break-all">{fp}</p>
            <p>
              Compare it with <code>pvenode cert info</code> on the node before you pin it: pinning what the server presents
              without comparing it is trust on first use.
            </p>
            <Button size="sm" variant="outline" onClick={() => setForm({ ...form, fingerprint: fp })}>
              It matches: pin this fingerprint
            </Button>
          </AlertDescription>
        </Alert>
      ) : null}
    </>
  )
}

function ConnectStep({ step, serviceId, adding, existing, loading, unreadable, onCreated, onRecheck, rechecking }: {
  adding: boolean
  existing?: CloudProvider
  step?: SetupStep
  serviceId: string
  loading: boolean
  unreadable: boolean
  onCreated: (id: string) => void
  onRecheck: () => void
  rechecking: boolean
}) {
  return (
    <StepCard
      n={2}
      title="Connect"
      step={step}
      description="Enter the API URL and token, then choose how to trust the certificate. Saving creates the provider with automatic attachment off."
    >
      {unreadable ? (
        <p className="text-sm text-muted-foreground">
          Without the setup status the page cannot tell whether a provider is saved, so it offers no form. The reason is
          shown above.
        </p>
      ) : loading ? (
        <Skeleton className="h-40" />
      ) : serviceId ? (
        <div className="flex flex-wrap items-center gap-3">
          <Button variant="outline" onClick={onRecheck} disabled={rechecking}>{rechecking ? "Checking…" : "Re-check"}</Button>
          <Link to={`/system/cloud-providers/${serviceId}`} className={LINK}>Change the connection on the provider page</Link>
        </div>
      ) : (
        <NewProvider adding={adding} existing={existing} onCreated={onCreated} />
      )}
    </StepCard>
  )
}

// ── Page ──────────────────────────────────────────────────────────────────────

export default function SetupPage() {
  const [params, setParams] = useSearchParams()
  const [tab, setTab] = useTabParam("prepare")
  const status = useSetupStatus(params.get("serviceId") ?? "")
  const invalidate = useInvalidateSetup()
  const providers = useAdminList<CloudProvider>("/admin/service")
  const clusters = (providers.data?.data ?? []).filter((p) => p.config?.provider === "proxmox")
  const adding = params.get("add") === "proxmox" && !!status.data?.serviceId
  const cluster = clusters.find((p) => p.id === status.data?.serviceId)
  const selected = adding ? undefined : status.data
  const serviceId = selected?.serviceId ?? ""
  const stepOf = (id: string) => selected?.steps.find((s) => s.id === id)
  // Status decides the setup path even if the cluster list is stale or unavailable.
  const additional = stepOf("golive")?.items.some((i) => i.id === "projects") ?? false
  const peers = !additional ? [] : providers.error ? undefined : clusters.filter((p) => p.id !== serviceId)
  const recheck = () => {
    void providers.refetch()
    void status.db.refetch()
    void status.live.refetch()
  }
  const selectCluster = (id: string) => {
    setParams((prev) => {
      const p = new URLSearchParams(prev)
      p.delete("add")
      p.set("serviceId", id)
      return p
    }, { replace: true })
  }

  return (
    <>
      <PageHeader
        title="Platform setup"
        eyebrow="System"
        description="Connect Proxmox, set networks, storage and templates, price the catalog, then go live."
        actions={
          <>
            {adding ? (
              <Button variant="outline" onClick={() => selectCluster(status.data!.serviceId)}>Cancel</Button>
            ) : serviceId ? (
              <Button variant="outline" onClick={() => setParams({ tab: "connect", serviceId, add: "proxmox" })}>Add another cluster</Button>
            ) : null}
            <Button variant="outline" onClick={recheck} disabled={status.live.isFetching}>
              {status.live.isFetching ? "Checking the cluster…" : "Check again"}
            </Button>
          </>
        }
      />
      <ErrorNote title="The cluster list could not be read" error={providers.error} />
      {clusters.length > 1 && serviceId ? (
        <div className="mb-4 flex flex-wrap items-center gap-3">
          <Label htmlFor="setup-cluster">Proxmox cluster</Label>
          <Select value={serviceId} onValueChange={selectCluster}>
            <SelectTrigger id="setup-cluster"><SelectValue /></SelectTrigger>
            <SelectContent>
              {clusters.map((p) => <SelectItem key={p.id} value={p.id}>{p.name || p.id}{p.config?.region && ` (${p.config.region})`}</SelectItem>)}
            </SelectContent>
          </Select>
        </div>
      ) : null}
      {status.db.error && status.live.error ? (
        <div className="mb-4"><ErrorNote title="The setup status could not be read" error={status.live.error} /></div>
      ) : status.live.error ? (
        <Alert className="mb-4">
          <AlertTitle>The cluster was not asked</AlertTitle>
          <AlertDescription>
            {errMsg(status.live.error)}. The states below come from the database only: Connect reads done once the provider
            is saved, without its connection checks, and Go live waits until the cluster answers.
          </AlertDescription>
        </Alert>
      ) : status.data && !status.data.live && serviceId ? (
        <p className="mb-4 text-sm text-muted-foreground">Asking the cluster… until it answers, the states come from the database only.</p>
      ) : null}

      <Tabs key={adding ? "add" : serviceId} value={adding && tab !== "prepare" ? "connect" : tab} onValueChange={setTab} orientation="vertical" className="gap-4 max-lg:flex-col">
        <TabsList className="h-fit w-full shrink-0 lg:w-60" aria-label="Setup steps">
          {SETUP_STEPS.map((s, i) => {
            const state = s.id === "prepare" ? undefined : stepOf(s.id)?.state
            const v = stateView(state)
            const label = s.id === "prepare" ? "manual" : v.label
            return (
              <TabsTrigger key={s.id} value={s.id} disabled={adding && i > 1} className="justify-start gap-2">
                <span className={cn("status-dot", state ? v.dot : "status-dot-muted")} aria-hidden="true" />
                <span>{i + 1}. {s.title}</span>
                <span className="sr-only">({label})</span>
              </TabsTrigger>
            )
          })}
        </TabsList>
        <div className="min-w-0 flex-1">
          <TabsContent value="prepare"><PrepareStep /></TabsContent>
          <TabsContent value="connect">
            <ConnectStep
              step={stepOf("connect")}
              serviceId={serviceId}
              adding={adding}
              existing={cluster}
              loading={!status.data}
              unreadable={!!status.db.error && !!status.live.error}
              onCreated={(id) => {
                selectCluster(id)
                invalidate()
              }}
              onRecheck={recheck}
              rechecking={status.live.isFetching}
            />
          </TabsContent>
          <TabsContent value="network">
            {additional && providers.isLoading ? <Skeleton className="h-40" /> : (
              <NetworkStep step={stepOf("network")} serviceId={serviceId} seedUrl={selected?.seedUrl ?? ""} peers={peers} />
            )}
          </TabsContent>
          <TabsContent value="storage"><StorageStep step={stepOf("storage")} serviceId={serviceId} /></TabsContent>
          <TabsContent value="templates"><TemplatesStep step={stepOf("templates")} serviceId={serviceId} /></TabsContent>
          <TabsContent value="catalog"><CatalogStep step={stepOf("catalog")} serviceId={serviceId} /></TabsContent>
          <TabsContent value="golive">
            <GoLiveStep status={selected} chooseProjects={additional} providerName={cluster?.name} />
          </TabsContent>
          <TabsContent value="managed"><ManagedStep step={stepOf("managed")} location={clusters.length > 1 ? serviceId : undefined} /></TabsContent>
        </div>
      </Tabs>
    </>
  )
}
