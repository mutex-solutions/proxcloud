// TLS certificates of a project, which the tls and https listeners of its load balancers present (backend:
// internal/platform/project/cloud_lb_certs.go). A certificate is uploaded, or, where the site offers it, got and renewed by
// the portal; no call returns a key. New content keeps the certificate's id, so no listener is edited; the page then says
// for each place whether it was seen with it.
import { useMemo, useState } from "react"
import { Link } from "react-router-dom"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import { Ban, CalendarSync, ListPlus, Plus, RefreshCw, Replace, ShieldCheck, Ship, Trash2 } from "lucide-react"
import { PageHeader } from "@/components/layout/PageHeader"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { EmptyState } from "@/components/empty-state"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { apiFetch } from "@/lib/api"
import { fmtDate, fmtDateTime } from "@/lib/format"
import { useProjectId } from "@/lib/hooks"
import { Snippet } from "@/pages/platform/SandboxApiKeys"
import { CertificateDialog } from "./CertificateDialog"
import { RevocationNote, RevocationPanel, RevokeDialog } from "./CertificateRevocation"
import {
  type CertificateAlarm, type CertificateOptions, type CertificatePlace, type LBCertificate, type RevokeTarget, askedNames, certificateHosts, certificateNames, certificatesKey, fetchCertificates, hasContent, neededItems, openItems, revocable, revokeTarget, useCertificateOptions, useDnsTokens,
} from "./certificates"
import { DnsTokens, TokenWay } from "./DnsTokens"
import { TodoItems } from "./TodoItems"

// Nothing is said of a load balancer that serves the certificate as it is now. A place says what was confirmed, not more:
// another change of the load balancer that waits holds it back too, and the reason names what it is.
const PLACE_TEXT: Record<CertificatePlace["state"], string> = {
  WAITING: "Waits for the certificate", UPDATING: "Being loaded", CURRENT: "", PARTIAL: "Confirmed on some appliances", BEHIND: "Not confirmed",
  DELIVERED: "Delivered, not seen in service", NEVER_SEEN: "Has not asked for it yet", CONFLICT: "Changed by somebody else",
}
// A state this console does not know is not CURRENT, and is not passed over.
const placeText = (p: CertificatePlace) => PLACE_TEXT[p.state] ?? "Not confirmed"

// What the portal does with a certificate it gets itself. Nothing is said of an upload that is in service.
function StatusNote({ cert: c, notTrusted }: { cert: LBCertificate; notTrusted: boolean }) {
  const status = c.status ?? "ACTIVE"
  if (c.source !== "acme" && status === "ACTIVE") return null
  const serves = hasContent(c) ? ", the one in use still serves" : ""
  const failed = hasContent(c) ? `Something is to be done${serves}` : "Could not be issued yet"
  const text = {
    ISSUING: `Being issued${serves}`, WAITING: `Waiting${serves}`, ACTIVE: c.renewAt ? `Renews by itself, about ${fmtDate(c.renewAt)}` : "Renews by itself",
    RENEW_FAILED: `Renewal failed${serves}`, ACTION_NEEDED: failed, DELETING: "Being deleted",
  }[status]
  return (
    <div className="grid text-xs text-muted-foreground">
      <span className={status === "RENEW_FAILED" || status === "ACTION_NEEDED" ? "font-medium text-warning-text" : undefined}>{text}</span>
      {c.reason && <span className="wrap-anywhere">{c.reason}</span>}
      {status !== "ACTIVE" && c.nextTryAt && <span>Next try about {fmtDateTime(c.nextTryAt)}</span>}
      {notTrusted && <span className="font-medium text-warning-text">Not publicly trusted</span>}
    </div>
  )
}

// The alarms of a certificate, whoever renews it. Nobody may have got the mail, so what became of it is said beside each.
const MAIL_TEXT: Record<NonNullable<CertificateAlarm["mail"]>, string> = {
  sent: "A mail about it was sent.", failed: "The mail about it could not be sent.", skipped: "No mail was sent: this site sends none about it.",
}
function AlarmNotes({ alarms }: { alarms?: CertificateAlarm[] }) {
  return alarms?.map((a, i) => (
    <p key={i} className="text-xs text-warning-text wrap-anywhere"><span className="font-medium">{a.message}</span> {a.mail && MAIL_TEXT[a.mail]}</p>
  ))
}

// What a certificate's dates mean today: "" while it has more than 30 days left.
function certificateExpiry(c: Pick<LBCertificate, "notAfter" | "notBefore">, now = Date.now()): { kind: "error" | "warn" | ""; text: string } {
  const days = Math.floor((new Date(c.notAfter).getTime() - now) / 86_400_000)
  if (days < 0) return { kind: "error", text: "Expired" }
  if (new Date(c.notBefore).getTime() > now) return { kind: "warn", text: "Not valid yet" }
  if (days <= 30) return { kind: "warn", text: days === 0 ? "Expires today" : `Expires in ${days} day${days === 1 ? "" : "s"}` }
  return { kind: "", text: "" }
}

export function ExpiryNote({ cert }: { cert: Pick<LBCertificate, "notAfter" | "notBefore" | "generation"> }) {
  if (!hasContent(cert)) return <span className="text-xs text-muted-foreground">Not issued yet</span>
  const e = certificateExpiry(cert)
  if (!e.kind) return null
  return <span className={e.kind === "error" ? "text-xs font-medium text-destructive" : "text-xs font-medium text-warning-text"}>{e.text}</span>
}

// A first certificate that did not come: there is nothing to renew yet, but another try can be asked for.
const again = (c: LBCertificate) => !hasContent(c) && c.status !== "ISSUING"
// The portal gets this one, from an authority that the site still offers: only then a renewal can be asked for.
const renewable = (c: LBCertificate, options?: CertificateOptions) => !!options?.authorities?.some((a) => a.id === c.acme?.authority)

export default function CertificatesPage() {
  const pid = useProjectId()
  const qc = useQueryClient()
  const certs = useQuery({ queryKey: certificatesKey(pid), queryFn: () => fetchCertificates(pid), enabled: !!pid,
    refetchInterval: (q) => { // often while something is on its way, seldom for what may stay as it is for long
      // Waiting for nothing any more: what it waited for was just done, and it goes on in a moment.
      const states = q.state.data?.flatMap((c) => [c.status === "WAITING" && !neededItems(c.items).length ? "ISSUING" : c.status ?? "ACTIVE", ...(c.places?.map((p) => p.state) ?? []), ...(c.revocation && c.revocation.state !== "REVOKED" ? [c.revocation.state] : [])]) ?? []
      return states.some((s) => s === "UPDATING" || s === "ISSUING" || s === "DELETING") ? 5000 : states.some((s) => s !== "CURRENT" && s !== "ACTIVE") ? 30_000 : false
    } })
  const invalidate = () => void qc.invalidateQueries({ queryKey: certificatesKey(pid) })

  // Before an answer, and after a read that failed, nothing is known, which is not the same as nothing being there.
  const offer = useCertificateOptions(pid)
  const options = offer.data
  const issues = !!options?.authorities?.length
  const tokens = useDnsTokens(pid)
  const unread = [
    { what: "What this site offers for certificates", error: offer.error },
    { what: "The DNS tokens of this project", error: tokens.error },
  ].filter((r) => r.error)
  const used = issues || (options && !offer.error ? false : undefined)
  const stored = tokens.data?.length || !tokens.error ? tokens.data : undefined
  const annotation = options?.clusterAnnotation

  const [form, setForm] = useState<{ mode: "new" | "replace" | "managed"; target?: LBCertificate } | null>(null)
  const [toDelete, setToDelete] = useState<LBCertificate | null>(null)
  const [toRevoke, setToRevoke] = useState<RevokeTarget | null>(null)
  const [inCluster, setInCluster] = useState<LBCertificate | null>(null)
  const { mutate: renew, isPending: renewing } = useMutation({
    mutationFn: (c: LBCertificate) => apiFetch(`/project/${pid}/certificates/${c.id}/renew`, { method: "POST", body: {} }),
    onSuccess: (_, c) => {
      toast.success(hasContent(c) ? `Certificate ${c.name} is being renewed, with a new key` : `The portal tries again to get certificate ${c.name}`)
      invalidate()
    },
    onError: (e: Error) => toast.error(e.message),
  })
  const del = useMutation({
    mutationFn: (c: LBCertificate) => apiFetch(`/project/${pid}/certificates/${c.id}`, { method: "DELETE" }),
    onSuccess: () => { toast.success("Certificate deleted"); setToDelete(null); invalidate() },
    onError: (e: Error) => { toast.error(e.message); setToDelete(null) },
  })
  const columns = useMemo<ColumnDef<LBCertificate, any>[]>(
    () => [
      { id: "name", accessorFn: (c) => c.name, header: sortableHeader("Name"), cell: ({ getValue, row: { original: c } }) => (
        <div className="grid">
          <span className="font-medium">{getValue()}</span>
          {/* Of the certificate that serves, and only before there is one of what is asked for. */}
          <StatusNote cert={c} notTrusted={(hasContent(c) ? c.public : options?.authorities?.find((a) => a.id === c.acme?.authority)?.public) === false} />
          <RevocationNote cert={c} />
          <AlarmNotes alarms={c.alarms} />
        </div>
      ) },
      {
        id: "names", accessorFn: (c) => certificateNames(c).join(", "), header: "Valid for",
        cell: ({ row, getValue }) => <span className="text-sm">{getValue() || <span className="text-muted-foreground">No name ({row.original.subject})</span>}</span>,
      },
      {
        id: "expires", accessorFn: (c) => c.notAfter, header: sortableHeader("Expires"),
        cell: ({ row }) => <div className="grid">{hasContent(row.original) && <span className="text-sm">{fmtDate(row.original.notAfter)}</span>}<ExpiryNote cert={row.original} /></div>,
      },
      { id: "key", accessorFn: (c) => c.keyType, header: "Key", cell: ({ getValue }) => <span className="text-sm text-muted-foreground">{getValue() || "—"}</span> },
      {
        id: "fingerprint", accessorFn: (c) => c.fingerprint, header: "SHA-256 fingerprint",
        cell: ({ getValue }) => getValue() ? <span className="font-mono text-xs" title={getValue()}>{String(getValue()).slice(0, 16)}…</span> : "—",
      },
      {
        id: "usedBy", accessorFn: (c) => c.usedBy.join(", "), header: "Used by",
        cell: ({ row }) => {
          const { places, usedBy } = row.original
          if (!usedBy.length && !places?.length) return <span className="text-sm text-muted-foreground">No listener</span>
          const current = places?.filter((p) => p.state === "CURRENT").length ?? 0
          return (
            <div className="grid gap-1 text-sm">
              {places && places.length > 1 && current < places.length && <span className="text-xs">{current} of {places.length} places current</span>}
              {(places ?? usedBy.map((name): CertificatePlace => ({ kind: "load-balancer", ref: name, name, state: "CURRENT" }))).map((p) => (
                <div key={`${p.kind}/${p.ref}`}>
                  <span className="text-muted-foreground">{p.name}</span>
                  {placeText(p) && <span className="ml-2 text-xs font-medium text-warning-text">{placeText(p)}</span>}
                  {p.reason && <p className="text-xs text-muted-foreground">{p.reason}</p>}
                </div>
              ))}
            </div>
          )
        },
      },
      {
        id: "actions", header: () => null, enableSorting: false, meta: { width: "w-52" },
        cell: ({ row: { original: c } }) => (
          <div className="flex flex-wrap justify-end">
            {renewable(c, options) && (
              <Button variant="ghost" size="sm" disabled={renewing || c.status === "ISSUING" || c.status === "DELETING"} onClick={() => renew(c)}
                aria-label={again(c) ? `Try again to get certificate ${c.name}` : `Renew certificate ${c.name} now`}>
                <CalendarSync aria-hidden="true" /> {again(c) ? "Try again" : "Renew now"}
              </Button>
            )}
            {renewable(c, options) && revocable(c) && (
              <Button variant="ghost" size="sm" onClick={() => setToRevoke(revokeTarget(c))} aria-label={`Revoke certificate ${c.name}`}><Ban aria-hidden="true" /> Revoke</Button>
            )}
            {/* Files of the customer's are the way out for one the portal cannot renew, and one it holds back. */}
            {(hasContent(c) || !renewable(c, options)) && (
              <Button variant="ghost" size="sm" onClick={() => setForm({ mode: "replace", target: c })} aria-label={`Replace certificate ${c.name}`}>
                <Replace aria-hidden="true" /> Replace
              </Button>
            )}
            {issues && (
              <Button variant="ghost" size="sm" onClick={() => setForm({ mode: "managed", target: c })} aria-label={c.acme ? `Change the names of certificate ${c.name}` : `Let the portal renew certificate ${c.name}`}>
                {c.acme ? <><ListPlus aria-hidden="true" /> Names</> : <><CalendarSync aria-hidden="true" /> Let the portal renew</>}
              </Button>
            )}
            {annotation && (
              <Button variant="ghost" size="sm" onClick={() => setInCluster(c)} aria-label={`Use certificate ${c.name} in a cluster`}><Ship aria-hidden="true" /> In a cluster</Button>
            )}
            <Button variant="ghost" size="sm" onClick={() => setToDelete(c)} aria-label={`Delete certificate ${c.name}`}>
              <Trash2 aria-hidden="true" /> Delete
            </Button>
          </div>
        ),
      },
    ],
    [options, issues, annotation, renew, renewing],
  )
  const revoking = certs.data?.find((c) => c.id === toRevoke?.id)
  const open = (certs.data ?? []).filter((c) => openItems(c.items).length > 0)

  return (
    <>
      <PageHeader
        title="Certificates"
        eyebrow="Network"
        description="TLS certificates for the TLS and HTTPS listeners of your load balancers."
        actions={
          <>
            <Button variant="outline" size="sm" onClick={() => void certs.refetch()} disabled={certs.isFetching} aria-label="Refresh">
              <RefreshCw className={certs.isFetching ? "size-4 animate-spin" : "size-4"} />
            </Button>
            <Button size="sm" onClick={() => setForm({ mode: "new" })}><Plus className="size-4" /> {issues ? "New certificate" : "Upload certificate"}</Button>
          </>
        }
      />
      {open.map((c) => (
        <section key={c.id} className={`mb-4 grid grid-cols-1 gap-3 rounded-lg border p-4 ${neededItems(c.items).length ? "border-warning" : ""}`} aria-label={`To do for certificate ${c.name}`}>
          <p className="text-sm font-medium">
            {!neededItems(c.items).length ? `Certificate ${c.name} needs nothing. This is only an option.`
              : `${hasContent(c) ? `The certificate in use of ${c.name} still serves. The next one waits for this.` : `Certificate ${c.name} is not ready.`} The portal looks again by itself, also when this page is closed.`}
          </p>
          <TodoItems items={openItems(c.items)} extra={(item) => issues && (
            <TokenWay item={item} provider={options?.providers?.[0]} hosts={certificateHosts(askedNames(c) ?? [])} onDone={invalidate} />
          )} />
        </section>
      ))}
      {certs.data?.map((c) => <RevocationPanel key={c.id} cert={c} onRevokeNow={() => setToRevoke(revokeTarget(c))} />)}
      {certs.data && certs.data.length === 0 ? (
        <EmptyState icon={ShieldCheck} title="No certificates" hint={issues ? "Get one for your domain, or upload one with its key. A TLS or HTTPS listener of a load balancer names it."
          : "Upload a certificate and its key, then name it on a TLS or HTTPS listener of a load balancer."} />
      ) : (
        <DataTable columns={columns} data={certs.data ?? []} isLoading={certs.isLoading} error={certs.error as Error | null} pagination={false} />
      )}
      <p className="mt-4 text-xs text-muted-foreground" data-testid="cert-replace-note">
        Nothing renews an uploaded certificate for you. Before one expires, choose Replace and upload the new one: every listener that uses it
        gets it by itself, without closing open connections.{issues && " Or choose Let the portal renew, once."} The portal
        cannot revoke an uploaded certificate either: when somebody else may have its key, ask the authority that issued it, and replace it here.
      </p>

      {unread.length > 0 && (
        <div className="mt-4 flex flex-wrap items-center gap-3 text-sm text-muted-foreground" role="status">
          <div>{unread.map((r) => <p key={r.what}>{r.what} could not be read: {r.error?.message}</p>)}</div>
          <Button variant="outline" size="sm" disabled={offer.isFetching || tokens.isFetching} onClick={() => { void offer.refetch(); void tokens.refetch() }}>Try again</Button>
        </div>
      )}

      {!offer.isLoading && (issues || !!stored?.length) && <DnsTokens tokens={stored} providers={options?.providers ?? []} used={used} />}

      {revoking && toRevoke && <RevokeDialog pid={pid} cert={revoking} target={toRevoke} onClose={() => setToRevoke(null)} />}

      {form && <CertificateDialog pid={pid} mode={form.mode} target={form.target} onClose={() => setForm(null)} />}

      <Dialog open={!!inCluster && !!annotation} onOpenChange={(o) => !o && setInCluster(null)}>
        <DialogContent className="max-h-[90dvh] overflow-y-auto sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>Use {inCluster?.name} in a cluster</DialogTitle>
            <DialogDescription>
              Use the platform's public load balancer. It ends TLS and picks up renewals. The key stays out of the cluster.
              Traffic to your pods is plain HTTP.
            </DialogDescription>
          </DialogHeader>
          <div className="grid min-w-0 grid-cols-1 gap-3 text-sm">
            {!!options?.clustersToUpdate?.length && (
              <div className="grid gap-1 border border-warning/40 bg-warning/10 p-3">
                <p>Update these clusters first. Their controllers ignore the annotation and pass traffic through without TLS.</p>
                {options.clustersToUpdate.map((id) => (
                  <Link key={id} className="underline" to={`/p/${pid}/kubernetes/${encodeURIComponent(id)}`}>Update the cluster {id}</Link>
                ))}
              </div>
            )}
            <p>On a Service of type LoadBalancer:</p>
            <Snippet label="lines for a Service" text={`metadata:\n  annotations:\n    ${annotation}: ${inCluster?.id}\n    proxcloud.io/lb-tls-ports: "443"`} />
            <p>On a Gateway, whose listener on port 443 then says protocol: HTTP, since TLS has ended before it:</p>
            <Snippet label="lines for a Gateway" text={`spec:\n  infrastructure:\n    annotations:\n      ${annotation}: ${inCluster?.id}\n      proxcloud.io/lb-tls-ports: "443"`} />
          </div>
        </DialogContent>
      </Dialog>

      <Dialog open={!!toDelete} onOpenChange={(o) => !o && setToDelete(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete certificate</DialogTitle>
            <DialogDescription>
              Delete "{toDelete?.name}" and its private key? A certificate that a listener still uses is not deleted.
              {toDelete?.revocation && toDelete.revocation.state !== "REVOKED" && " The revocation that was asked for happens all the same."}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setToDelete(null)}>Cancel</Button>
            <Button variant="destructive" onClick={() => toDelete && del.mutate(toDelete)} disabled={del.isPending}>{del.isPending ? "Deleting…" : "Delete"}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
