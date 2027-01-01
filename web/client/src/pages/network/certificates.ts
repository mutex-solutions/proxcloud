import { useQuery } from "@tanstack/react-query"
import { ApiError, apiFetch } from "@/lib/api"

// Where a certificate is used (a load balancer that names it, for example), and what was seen of it there. Only CURRENT
// means that the certificate of now was seen in service.
export type CertificatePlace = {
  kind: string; ref: string; name: string; reason?: string
  state: "WAITING" | "UPDATING" | "CURRENT" | "PARTIAL" | "DELIVERED" | "BEHIND" | "NEVER_SEEN" | "CONFLICT"
}

// Something the portal cannot do itself, with the exact record to add. It looks again until it is right.
export type TodoItem = {
  id: string; kind: string; title: string; state: "READY" | "WAITING" | "CONFLICT" | "ERROR"
  required?: boolean // false: only an option, nothing waits for it
  message?: string; values?: { label: string; value: string }[]; checkedAt?: string
  replace?: string[] // what stands there now, when the API takes an agreement to replace exactly that
}

// A warning about a certificate, such as "Expires in 7 days", and what became of the mail about it.
export type CertificateAlarm = { message: string; mail?: "sent" | "failed" | "skipped" }

// The revocation of what the portal got for a certificate up to generation: of the one in use too, while that is the one of now.
export type CertificateRevocation = {
  state: "WAITING" | "REVOKING" | "REVOKED"; generation: number
  askedAt: string; revokeAt: string; revokedAt?: string // revokeAt: at the latest
  waitsFor?: CertificatePlace[]; message?: string; nextTryAt?: string
}

export type LBCertificate = {
  id: string; name: string; createdAt?: string
  subject: string; issuer: string; dnsNames: string[]; notBefore: string; notAfter: string
  fingerprint: string; keyType: string; chainLength: number
  usedBy: string[]; warnings?: string[]
  generation?: number // 0: it is still being issued and has no content yet
  places?: CertificatePlace[]
  // Of a certificate the portal gets and renews itself.
  source?: "upload" | "acme"
  status?: "ISSUING" | "WAITING" | "ACTIVE" | "RENEW_FAILED" | "ACTION_NEEDED" | "DELETING"
  names?: string[] // what was asked for
  acme?: { names: string[]; authority?: string; keyType?: string }
  public?: boolean // of the content of now, when the portal got it: false: no client trusts it, whatever acme asks for next
  reason?: string; nextTryAt?: string; renewAt?: string
  items?: TodoItem[]
  alarms?: CertificateAlarm[] // of an upload as well
  revoked?: boolean // the content of now is, whatever revocation speaks of: that may be one from before that is still open
  revocation?: CertificateRevocation
  mayServe?: CertificatePlace[] // beside places: what may still serve it although it names it no more
}

export const certificatesKey = (pid: string) => ["lb-certificates", pid]
export const fetchCertificates = (pid: string) => apiFetch<LBCertificate[]>(`/project/${pid}/certificates`)

export const hasContent = (c: Pick<LBCertificate, "generation">) => c.generation !== 0
// The certificate in use is itself what the revocation is of, until the new one is there. Else it is one from before.
export const revokesCurrent = (c: LBCertificate) => (c.revocation?.generation ?? 0) >= (c.generation ?? 1)
export const revocationWaits = (c: LBCertificate) => c.revocation?.state === "WAITING"
// Only what the portal got can be revoked by it, and one is asked for once. While that waits, the wait alone can be ended.
export const revocable = (c: LBCertificate) => c.public !== undefined && c.status !== "DELETING" && !c.revoked && !revokesCurrent(c) && !revocationWaits(c)
// What a click on Revoke is about: the end of a wait, or the certificate in use. It is kept from the click on, since the list is
// read again while the question is open, and by then another certificate may be the one that serves.
export type RevokeTarget = { id: string; generation: number; waiting: boolean }
export const revokeTarget = (c: LBCertificate): RevokeTarget => revocationWaits(c)
  ? { id: c.id, generation: c.revocation!.generation, waiting: true } : { id: c.id, generation: c.generation ?? 1, waiting: false }
export const askedNames = (c: LBCertificate) => c.acme?.names ?? c.names
// The names it is valid for, or, before the first content, the ones that were asked for.
export const certificateNames = (c: LBCertificate) => (hasContent(c) ? c.dnsNames : askedNames(c) ?? c.dnsNames)
// What has to be proved for them: a name and the wildcard below it are proved at one place.
export const certificateHosts = (names: string[]) => [...new Set(names.map((n) => n.replace(/^\*\./, "")))]
export const openItems = (items?: TodoItem[]) => (items ?? []).filter((i) => i.state !== "READY")
export const neededItems = (items?: TodoItem[]) => openItems(items).filter((i) => i.required !== false)

export const MAX_LISTENER_CERTIFICATES = 10 // of the API

// Older sites offer only Cloudflare, without field rules, levels or a guide.
export type DnsProvider = {
  id: string; name: string; levels?: string[]; reach?: string; proof?: string; guide?: string
  zones?: "list" | "named"; writes?: "values" | "guarded-set" | "set"
  fields: {
    name: string; label: string; secret: boolean; help: string
    optional?: boolean; kind?: "line" | "text" | "choice"; choices?: string[]; max?: number; pattern?: string
  }[]
}

// What the site offers for certificates, and nothing else is shown: a site that names no authority issues none, and one
// that names no annotation serves none on the load balancer of a cluster.
export type CertificateOptions = {
  providers?: DnsProvider[]
  authorities?: { id: string; name: string; public?: boolean }[]
  clusterAnnotation?: string
  clustersToUpdate?: string[]
}

// An API from before these routes has nothing of it. Any other error says nothing about what there is: no data, then.
export const orWhenOlder = <T>(none: T) => (e: unknown): T => {
  if (e instanceof ApiError && e.status === 404) return none
  throw e
}

export function useCertificateOptions(pid: string) {
  return useQuery({
    queryKey: ["certificate-options", pid],
    queryFn: () => apiFetch<CertificateOptions>(`/project/${pid}/certificate-options`).catch(orWhenOlder<CertificateOptions>({})),
    enabled: !!pid,
    retry: false,
  })
}

export type DnsRecord = { name: string; value: string }
export type DnsToken = {
  id: string; name: string; provider: string; levels?: string[]; createdAt?: string; checkedAt?: string; problem?: string
  zones: { name: string; zoneId: string; active: boolean; editable: boolean; provedFor?: string; checkedAt?: string }[]
  pending?: DnsRecord[]; leftover?: DnsRecord[]
}
export type DnsTokenCheck = DnsToken & { check?: { ok: boolean; zone?: string; record?: string; message: string } | null }

export const dnsTokensKey = (pid: string) => ["dns-credentials", pid]
export function useDnsTokens(pid: string) {
  return useQuery({
    queryKey: dnsTokensKey(pid),
    queryFn: () => apiFetch<DnsToken[]>(`/project/${pid}/dns-credentials`).catch(orWhenOlder<DnsToken[]>([])),
    enabled: !!pid,
    retry: false,
  })
}

// A name for the list, from a domain: lowercase letters, digits and dashes, at most 32, and none of taken.
export function nameFor(domain: string, taken: string[]): string {
  const slug = (max: number) => domain.replace(/^\*\./, "").toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-/, "").slice(0, max).replace(/-$/, "")
  let name = slug(32)
  for (let n = 2; name && taken.includes(name); n++) name = `${slug(28)}-${n}`
  return name
}

export const parseNames = (text: string) =>
  [...new Set(text.toLowerCase().split(/[\s,;]+/).map((n) => n.replace(/\.$/, "")).filter(Boolean))]
