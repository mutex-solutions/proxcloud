// The revocation of a certificate the portal got (backend: internal/platform/project/cloud_cert_revoke.go): a new one with a new
// key, and the authority declares the old one invalid, once nothing serves it any more or at once.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { apiFetch } from "@/lib/api"
import { fmtDate, fmtDateTime } from "@/lib/format"
import { type CertificatePlace, type LBCertificate, type RevokeTarget, type TodoItem, certificatesKey, neededItems, revokeTarget, revokesCurrent } from "./certificates"

function Places({ places }: { places: CertificatePlace[] }) {
  return (
    <ul className="grid list-disc gap-1 pl-5">
      {places.map((p) => <li key={`${p.kind}/${p.ref}`} className="wrap-anywhere">{p.name}{p.reason && <span className="text-muted-foreground">: {p.reason}</span>}</li>)}
    </ul>
  )
}

// Where the certificate of now is in service, or may be.
const servedAt = (c: LBCertificate) => [...(c.places ?? []), ...(c.mayServe ?? [])]

// How a revocation stands, in a word below the name of the certificate. RevocationPanel has the rest.
export function RevocationNote({ cert: c }: { cert: LBCertificate }) {
  const r = c.revocation
  if (!r && !c.revoked) return null
  if (r?.state === "REVOKED" && !c.revoked) return <span className="text-xs text-muted-foreground">The certificate before was revoked on {fmtDate(r.revokedAt)}</span>
  return (
    <span className="text-xs font-medium text-warning-text">
      {c.revoked ? "This certificate is revoked" : `${revokesCurrent(c) ? "This certificate" : "The certificate before"} is to be revoked`}
    </span>
  )
}

// Every revocation that somebody may have to look at, above the table: one of the certificate that is still in use, and one that
// is not done: it waits, with what it waits for, or the authority has not done it yet. Both may be there at once.
export function RevocationPanel({ cert: c, onRevokeNow }: { cert: LBCertificate; onRevokeNow: () => void }) {
  const open = c.revocation && c.revocation.state !== "REVOKED" ? c.revocation : undefined
  if (!open && !c.revoked) return null
  const old = revokesCurrent(c) ? `certificate of ${c.name} that is in use` : `certificate that ${c.name} had before`
  return (
    <section className="mb-4 grid grid-cols-1 justify-items-start gap-3 rounded-lg border border-warning p-4 text-sm" aria-label={`Revocation of certificate ${c.name}`}>
      {c.revoked && (
        <p className="font-medium wrap-anywhere">
          Certificate {c.name} is revoked{servedAt(c).length > 0 && ", and may still be in use. Clients that check it refuse the connection until the new one is there"}.
        </p>
      )}
      {c.revoked && c.reason && <p className="text-muted-foreground wrap-anywhere">{c.reason}</p>}
      {open && (
        <p className="font-medium wrap-anywhere">
          {open.state === "WAITING" ? `The ${old} is revoked when the new one is in service everywhere, on ${fmtDateTime(open.revokeAt)} at the latest.` : `The authority is asked to revoke the ${old}.`}
        </p>
      )}
      {open?.message && <p className="text-muted-foreground wrap-anywhere">{open.message}{open.nextTryAt && `. Next try about ${fmtDateTime(open.nextTryAt)}`}</p>}
      {open?.state === "WAITING" && !!open.waitsFor?.length && <div>Not there yet:<Places places={open.waitsFor} /></div>}
      {open?.state === "WAITING" && <Button variant="outline" size="sm" onClick={onRevokeNow} aria-label={`Revoke the old certificate of ${c.name} now`}>Revoke now</Button>}
    </section>
  )
}

const CHECK_LIMIT_MS = 15_000 // a key that leaked does not wait for a question that is not answered

// t is what was clicked, and stays while cert is read again.
export function RevokeDialog({ pid, cert: c, target: t, onClose }: { pid: string; cert: LBCertificate; target: RevokeTarget; onClose: () => void }) {
  const qc = useQueryClient()
  const revoke = useMutation({
    mutationFn: (now: boolean) => apiFetch(`/project/${pid}/certificates/${c.id}/renew`, { method: "POST",
      body: { ...(now ? { revokeNow: true } : { revokeOld: true }), generation: t.generation } }),
    onSuccess: (_, now) => {
      toast.success(now ? `The revocation of the old certificate of ${c.name} was requested. This page says when the authority has done it` : `Certificate ${c.name} is being renewed. The old one is revoked after that`)
      void qc.invalidateQueries({ queryKey: certificatesKey(pid) })
      onClose()
    },
    onError: (e: Error) => toast.error(e.message),
  })
  // What was clicked is not there any more: a wait that has ended, a certificate that has a successor or that somebody else revokes.
  const now = revokeTarget(c)
  const moved = !revoke.isPending && (now.generation !== t.generation || now.waiting !== t.waiting || (!t.waiting && (revokesCurrent(c) || !!c.revoked)))
  // Without a successor every place serves what is to be revoked, also one that is CURRENT.
  const replaced = (c.generation ?? 1) > t.generation
  const breaks = replaced ? c.revocation?.waitsFor?.filter((p) => p.kind !== "certificate") ?? [] : servedAt(c)
  // What would hold up the new certificate, asked before the click: a limit is not known from the one in use.
  const check = useQuery({ queryKey: ["certificate-check", pid, c.acme], enabled: !t.waiting && !!c.acme, retry: false, staleTime: 0, gcTime: 0,
    queryFn: async () => (await Promise.race([
      apiFetch<TodoItem[] | null>(`/project/${pid}/certificates/check`, { method: "POST", body: c.acme }),
      new Promise<never>((_, no) => setTimeout(() => no(new Error("no answer came")), CHECK_LIMIT_MS)),
    ])) ?? [] })
  const failed = c.status === "WAITING" || c.status === "RENEW_FAILED" || c.status === "ACTION_NEEDED"
  const heldUp = replaced ? [] : failed && c.reason ? [c.reason] : neededItems(check.data).map((i) => [i.title, i.message].filter(Boolean).join(". "))
  const blocked = revoke.isPending || check.isLoading
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-xl">
        <DialogHeader>
          <DialogTitle className="wrap-anywhere">{t.waiting ? `Revoke the old certificate of ${c.name} now` : `Revoke certificate ${c.name}`}</DialogTitle>
          <DialogDescription>
            {t.waiting ? "The authority declares the old certificate invalid at once, wherever it is still served. This cannot be undone."
              : "For a key that somebody else may have. The portal gets a new certificate with a new key, and the authority declares the old one invalid. This cannot be undone."}
          </DialogDescription>
        </DialogHeader>
        {moved ? <p role="alert" className="text-sm font-medium text-warning-text">This certificate changed while the question was open, so nothing was requested. Cancel, and look at what the page says now.</p> : (
          <div className="grid min-w-0 grid-cols-1 gap-3 text-sm">
            {!t.waiting && <p><span className="font-medium">Renew and revoke</span> waits until the new certificate was seen in service everywhere, for 24 hours at most. After that the old one is revoked all the same.</p>}
            <p><span className="font-medium">Revoke now</span> does not wait. {breaks.length ? "Until they have the new certificate, clients that check may refuse connections to:" : "Nothing was seen that still serves the old one."}</p>
            {breaks.length > 0 && <Places places={breaks} />}
            {heldUp.length > 0 && <p className="font-medium text-warning-text wrap-anywhere">The new certificate is held up at the moment, and what is revoked breaks until it is there. {heldUp.join(". ")}</p>}
            {check.isLoading && <p role="status" className="text-muted-foreground">Checking whether anything holds up the new certificate…</p>}
            {check.isError && !heldUp.length && <p className="font-medium text-warning-text wrap-anywhere">Whether anything holds up the new certificate could not be checked: {check.error.message}. If something does, what is revoked breaks until it is there.</p>}
          </div>
        )}
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          {!moved && <Button variant={t.waiting ? "destructive" : "outline"} onClick={() => revoke.mutate(true)} disabled={blocked}>Revoke now</Button>}
          {!moved && !t.waiting && <Button variant="destructive" onClick={() => revoke.mutate(false)} disabled={blocked}>Renew and revoke</Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
