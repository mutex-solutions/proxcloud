import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ApiError, apiFetch } from "@/lib/api"
import { useAuth } from "@/lib/auth"
import { copy } from "@/lib/copy"
import { useProject } from "@/lib/hooks"
import type { CloudFunction, FunctionDomainView, FunctionLimits } from "@/lib/types"
import { type TodoItem, neededItems, useCertificateOptions } from "@/pages/network/certificates"
import { TokenWay } from "@/pages/network/DnsTokens"
import { TodoItems } from "@/pages/network/TodoItems"
import { holds, useOrg } from "@/pages/org/useOrg"
import { functionPath } from "./useFunctionBuilds"

const guide = "/docs/guides/functions"

export function FunctionEndpoints({ pid, fn, limits, onChanged }: {
  pid: string; fn: CloudFunction; limits?: FunctionLimits; onChanged: () => void
}) {
  const sub = useAuth().user?.profile.sub
  const { project } = useProject(pid)
  const { org, error } = useOrg(pid)
  const owningOrg = !error && org?.id === project?.organizationId ? org : undefined
  const owner = !!sub && (!project?.organizationId || !!owningOrg) && project?.memberships?.some((m) => m.sub === sub && m.role === "OWNER")
  const manage = !!owner || holds(owningOrg?.currentUserPermissions, "project:cloud_resource:manage")
  const apiAccess = !!owner || holds(owningOrg?.currentUserPermissions, "project:cloud_resource:api_access")
  const path = functionPath(pid, fn.id)
  return (
    <>
      {limits?.publicDomain && <PublicAccess path={path} fn={fn} domain={limits.publicDomain} manage={manage} onChanged={onChanged} />}
      <CustomDomain pid={pid} path={`${path}/domain`} fn={fn} offered={limits?.customDomains === true} manage={manage} apiAccess={apiAccess} />
    </>
  )
}

function PublicAccess({ path, fn, domain, manage, onChanged }: {
  path: string; fn: CloudFunction; domain: string; manage: boolean; onChanged: () => void
}) {
  const [confirm, setConfirm] = useState(false)
  const isPublic = fn.exposure === "public"
  const anonymous = fn.auth === "none"
  const url = `https://${fn.host.split(".", 1)[0]}.${domain}`
  const save = useMutation({
    mutationFn: async (choice: "private" | "token" | "none") => {
      const body = choice === "private" ? { exposure: "private" } : { exposure: "public", auth: choice }
      try {
        await apiFetch(path, { method: "PATCH", body })
      } catch {
        throw new Error("Could not update public access. Check that public access is still offered and try again.")
      }
    },
    onSettled: () => { setConfirm(false); onChanged() },
  })
  return (
    <section className="mt-4 grid gap-2 border p-3" aria-labelledby="fn-public-access">
      <h3 id="fn-public-access" className="text-sm font-medium">Public access</h3>
      <p className="text-sm" role="status">{isPublic ? `Public · ${anonymous ? "no caller token required" : "caller token required"}` : "Private"}</p>
      {isPublic && <p className="text-sm">Native public URL: <code className="break-all">{url}</code></p>}
      <p className="text-xs text-muted-foreground">
        The internal URL is unchanged. Public callers use the same access policy on the native public URL and any custom domain. See <a className="underline" href={`${guide}#caller-token`} target="_blank" rel="noreferrer">caller token setup</a>.
      </p>
      {manage && <div className="flex flex-wrap gap-2">
        {isPublic && <Button size="sm" variant="outline" disabled={save.isPending} onClick={() => save.mutate("private")}>Make private</Button>}
        {(!isPublic || anonymous) && <Button size="sm" variant="outline" disabled={save.isPending} onClick={() => save.mutate("token")}>
          {isPublic ? "Require caller token" : "Make public with caller token"}
        </Button>}
        {isPublic && !anonymous && <Button size="sm" variant="outline" disabled={save.isPending} onClick={() => setConfirm(true)}>Allow anonymous calls…</Button>}
      </div>}
      {save.isPending && <p className="text-sm" role="status">Updating public access…</p>}
      {save.error && <p className="text-sm text-destructive" role="alert">{save.error.message}</p>}
      <Dialog open={confirm && manage && isPublic && !anonymous} onOpenChange={setConfirm}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Allow anonymous calls?</DialogTitle>
            <DialogDescription>Anyone on the internet can call this function without a caller token, on both public URLs. Those requests can start instances and incur charges for this project.</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" disabled={save.isPending} onClick={() => setConfirm(false)}>Cancel</Button>
            <Button variant="destructive" disabled={save.isPending} onClick={() => save.mutate("none")}>{save.isPending ? "Updating…" : "Allow without a token"}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </section>
  )
}

const statusText: Record<FunctionDomainView["status"], string> = {
  PENDING_DNS: "Waiting for traffic DNS",
  ISSUING: "Issuing certificate",
  ACTIVE: "Active",
  BLOCKED: "Blocked",
  REMOVING: "Removing",
}
const remedy = new Map([
  ["DNS_MISSING", "Publish the traffic CNAME exactly as shown and wait for DNS propagation."],
  ["DNS_UNAVAILABLE", "Public DNS could not be checked. Keep the CNAME in place and check that your DNS provider is responding."],
  ["CERT_DNS", "The separate DNS-01 proof for this hostname cannot be written. Check your DNS token or connected zone, or add the _acme-challenge CNAME if this location offers one."],
  ["CERT_PENDING", "Certificate issuance is queued. Check back after DNS has propagated."],
  ["CA_RETRY", "The certificate authority will be retried automatically. Check the DNS-01 setup if this persists."],
  ["DELIVERY", "The certificate could not be published yet. If this persists, contact your operator."],
  ["IN_USE", "This hostname is not available. Check that you control it, or remove the binding and choose another hostname."],
  ["EDGE_FULL", "This location has reached its domain limit. Keep the CNAME in place and wait for a slot, or contact your operator."],
  ["CERT_QUOTA", "The project has reached its certificate limit, which counts custom domains too. Delete a certificate that nothing uses or contact your operator."],
  ["NOT_ELIGIBLE", "Public serving is paused. Check the function's exposure, suspension and project eligibility."],
  ["DNS_LOST", "Restore the traffic CNAME exactly as shown to prove ownership again."],
  ["CERT_UNAVAILABLE", "No usable certificate is available. Check DNS-01 setup or contact your operator."],
])

// What the certificate of the domain waits for, here because a site can offer functions and hide the Certificates page.
// The order looks again by itself once the record is there or a token was connected.
function CertificateSetup({ pid, hostname }: { pid: string; hostname: string }) {
  const options = useCertificateOptions(pid)
  const check = useQuery({
    queryKey: ["certificate-check", pid, hostname],
    queryFn: async () => (await apiFetch<TodoItem[] | null>(`/project/${pid}/certificates/check`, { method: "POST", body: { names: [hostname] } })) ?? [],
    staleTime: 0, gcTime: 0, retry: false,
    refetchInterval: (q) => (neededItems(q.state.data).length ? 10_000 : false),
  })
  return (
    <div className="grid min-w-0 grid-cols-1 gap-2 border p-3" role="group" aria-label="Certificate DNS setup">
      {check.data ? check.data.length ? (
        <TodoItems items={check.data} extra={(item) => <TokenWay item={item} providers={options.data?.providers} hosts={[hostname]} onDone={() => void check.refetch()} />} />
      ) : <p className="text-sm">Nothing to do.</p>
        : check.isError ? (
          <div className="flex flex-wrap items-center gap-2">
            <p className="text-sm text-destructive" role="alert">Could not check the DNS setup of the certificate.</p>
            <Button variant="outline" size="sm" disabled={check.isFetching} onClick={() => void check.refetch()}>Check again</Button>
          </div>
        ) : <p className="text-sm text-muted-foreground" role="status">Checking the DNS setup of the certificate…</p>}
    </div>
  )
}

async function readDomain(path: string) {
  try {
    const binding = await apiFetch<FunctionDomainView>(path)
    return binding?.trafficRecord?.type === "CNAME" ? binding : false
  } catch (e) {
    if (e instanceof ApiError) {
      if (e.status === 404) return null
      if ([401, 403, 405, 501].includes(e.status)) return false
    }
    throw new Error("Could not check custom domain status.")
  }
}

function CustomDomain({ pid, path, fn, offered, manage, apiAccess }: {
  pid: string; path: string; fn: CloudFunction; offered: boolean; manage: boolean; apiAccess: boolean
}) {
  const qc = useQueryClient()
  const [hostname, setHostname] = useState("")
  const [removeTarget, setRemoveTarget] = useState<string>()
  const filter = { queryKey: ["function-domain", path], exact: true }
  const domain = useQuery({
    queryKey: filter.queryKey,
    queryFn: () => readDomain(path),
    // Reopening details must check for new bindings and permission changes even while the cache is fresh.
    refetchOnMount: "always",
    retry: false,
    refetchInterval: (q) => q.state.data ? 4000 : false,
  })
  const mutation = useMutation({
    mutationFn: async (hostname?: string) => {
      try {
        if (hostname) return await apiFetch<FunctionDomainView>(path, { method: "POST", body: { hostname } })
        await apiFetch(path, { method: "DELETE" })
      } catch (e) {
        const status = e instanceof ApiError ? e.status : undefined
        throw new Error(!hostname ? "Could not remove the custom domain. Check your access and try again."
          : status === 400 ? "Enter a valid subdomain you control, without a scheme, path, wildcard or port."
          : status === 403 ? "Adding a domain is not allowed for this function or project. Check public access and your permissions."
          : status === 409 ? "A binding already exists, removal is in progress, or the project has reached its domain limit."
          : status === 503 ? "Custom domain setup is not ready at this location. Try again later or contact your operator."
          : "Could not add the custom domain. Try again.")
      }
    },
    onSettled: async (binding, error) => {
      if (!error) {
        setHostname("")
        setRemoveTarget(undefined)
      }
      await qc.cancelQueries(filter)
      if (binding) qc.setQueryData(filter.queryKey, binding)
      await qc.invalidateQueries(filter)
    },
  })
  const binding = domain.isFetchedAfterMount && domain.data ? domain.data : undefined
  const canAdd = offered && manage && apiAccess
  if ((!binding && !canAdd) || (domain.isFetchedAfterMount && domain.data === false)) return null
  const canRemove = manage && binding && binding.status !== "REMOVING"
  const expires = binding?.certificateNotAfter
  const record = binding?.trafficRecord
  return (
    <section className="mt-4 grid gap-2 border p-3" aria-labelledby="fn-custom-domain">
      <h3 id="fn-custom-domain" className="text-sm font-medium">Custom domain</h3>
      {domain.isError && <div className="flex flex-wrap items-center gap-2">
        <p className="text-sm text-destructive" role="alert">{domain.error.message}</p>
        <Button variant="outline" size="sm" disabled={domain.isFetching} onClick={() => void domain.refetch()}>Retry status check</Button>
      </div>}
      {mutation.error && <p className="text-sm text-destructive" role="alert">{mutation.error.message}</p>}
      {binding && record ? (
        <>
          <div className="grid gap-1 text-sm" role="status">
            <p><span className="font-medium">{statusText[binding.status] ?? "Status unavailable"}</span> · <bdi className="break-all">{binding.hostname}</bdi></p>
            {binding.reasonCode && <p className="text-xs text-muted-foreground">{remedy.get(binding.reasonCode) ?? "Check the setup or contact your operator."}</p>}
          </div>
          {binding.status === "ACTIVE" && !domain.isError && binding.url === `https://${binding.hostname}` && (
            <a className="break-all text-sm underline" href={binding.url} target="_blank" rel="noreferrer">{binding.url}</a>
          )}
          {expires && <p className="text-xs text-muted-foreground">Certificate expires <time dateTime={expires}>{new Date(expires).toLocaleString()}</time>.</p>}
          {binding.removalAt && <p className="text-xs text-muted-foreground">After <time dateTime={binding.removalAt}>{new Date(binding.removalAt).toLocaleString()}</time>, this domain is removed as soon as a check finds the traffic CNAME wrong or missing. If you add it again later, it gets a new CNAME target.</p>}
          {binding.status === "REMOVING" ? <p className="text-xs text-muted-foreground">You can delete the traffic CNAME from your DNS provider now.</p> : (
            <>
              <p className="text-sm">Traffic CNAME: <code className="break-all">{record.name}</code> to <code className="break-all">{record.target}</code></p>
              <Button className="justify-self-start" size="sm" variant="outline" onClick={() => void copy("CNAME target", record.target)}>Copy CNAME target</Button>
              <p className="text-xs text-muted-foreground">Use a DNS-only CNAME, without proxying or flattening. Keep it in place while you use the domain.</p>
              <p className="text-xs text-muted-foreground">Certificate issuance and renewal use a separate DNS-01 proof. Set up a <a className="underline" href={`${guide}#custom-domains`} target="_blank" rel="noreferrer">project DNS credential, connected zone or supported delegation</a>. The traffic CNAME does not set this up.</p>
              <p className="text-xs text-muted-foreground">Without a DNS token or connected zone, a CNAME for <code>_acme-challenge</code> does it where this location offers one. Once the traffic CNAME is found, a manager of the project sees here what to add.</p>
              {manage && (binding.reasonCode === "CERT_DNS" || binding.reasonCode === "CA_RETRY") && <CertificateSetup pid={pid} hostname={binding.hostname} />}
            </>
          )}
          {canRemove && <Button className="justify-self-start" size="sm" variant="outline" disabled={mutation.isPending || domain.isError} onClick={() => setRemoveTarget(record.target)}>Remove domain…</Button>}
          <Dialog open={!!canRemove && !domain.isError && removeTarget === record.target} onOpenChange={(open) => { if (!open) setRemoveTarget(undefined) }}>
            <DialogContent>
              <DialogHeader>
                <DialogTitle>Remove custom domain?</DialogTitle>
                <DialogDescription>Remove {binding.hostname} from this function? After confirming, delete its traffic CNAME at your DNS provider. The native URLs will not change.</DialogDescription>
              </DialogHeader>
              {mutation.error && <p className="text-sm text-destructive" role="alert">{mutation.error.message}</p>}
              <DialogFooter>
                <Button variant="outline" disabled={mutation.isPending} onClick={() => setRemoveTarget(undefined)}>Cancel</Button>
                <Button variant="destructive" disabled={mutation.isPending} onClick={() => mutation.mutate(undefined)}>{mutation.isPending ? "Removing…" : "Confirm removal"}</Button>
              </DialogFooter>
            </DialogContent>
          </Dialog>
        </>
      ) : domain.isError ? null : !domain.isFetchedAfterMount ? <p role="status" className="text-sm">Checking custom domain…</p>
        : fn.exposure !== "public" || fn.suspended ? <p className="text-sm">{fn.suspended ? "Resume this function before adding a domain." : "Make this function public before adding a domain."}</p>
        : <form className="grid gap-2" onSubmit={(e) => {
          e.preventDefault()
          if (hostname.trim() && !mutation.isPending && domain.data === null) mutation.mutate(hostname.trim())
        }}>
          <Label htmlFor="fn-hostname">Custom hostname</Label>
          <Input id="fn-hostname" placeholder="api.example.com" autoComplete="off" autoCapitalize="none" spellCheck={false} maxLength={254} value={hostname} onChange={(e) => setHostname(e.target.value)} disabled={mutation.isPending} />
          <Button className="justify-self-start" size="sm" type="submit" disabled={!hostname.trim() || mutation.isPending}>{mutation.isPending ? "Adding…" : "Add domain"}</Button>
        </form>}
    </section>
  )
}
