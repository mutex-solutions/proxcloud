// TLS certificates of a project's load balancers, and its DNS tokens. Without a hook the site is what today's API is: it
// takes uploads and tokens and gets no certificate itself.
//   __mockIssuing       the site gets certificates itself: it names an authority and the annotation for a cluster
//   __mockRecordsRight  the records the customer has to add are there now
//   __mockCertificates  laid over the certificates in the list, by name
//   __mockDnsTokens     the tokens that are stored already
//   __mockDnsProviders  "legacy" has no field rules; "multiple" adds a made-up provider
//   __mockRenewed       what the page sent with each renewal
// idle.example.info is in a zone of this project that the domain does not use. Names below example.org need nothing (of quiet.example.org nothing is said), except busy.example.org, whose weekly limit at Let's Encrypt is used; example.net is at Cloudflare;
// shop-3f9a1c.az1.apps.example.com is the automatic name of a server of the project, and no other name below apps.example.com is; any other domain needs a CNAME. A token with "refused" in it is not taken, one with "readonly" may not write,
// "wide" sees example.edu as well and "elsewhere" that one alone.
import { ApiError } from "@/lib/api"
import { type CertificatePlace, type DnsProvider, type DnsToken, type LBCertificate, type TodoItem, certificateHosts } from "@/pages/network/certificates"
import { on } from "../router"
import { db } from "../db"

const hooks = () => globalThis as { __mockIssuing?: boolean; __mockRecordsRight?: boolean; __mockCertificates?: Record<string, Partial<LBCertificate>>; __mockDnsTokens?: DnsToken[]; __mockDnsProviders?: "multiple" | "guarded" | "legacy"; __mockRenewed?: object[] }

// What each certificate says, and never its key. prj-aurora holds one with months left and one that expires in days.
type MockCert = Omit<LBCertificate, "usedBy" | "places" | "items" | "generation"> & { reads?: number; woken?: boolean }
const inDays = (n: number) => new Date(Date.now() + n * 86_400_000).toISOString()
const certificates: Record<string, MockCert[]> = {
  "prj-aurora": [
    { id: "c0ffee00000000000000000000000001", name: "shop-2027", createdAt: inDays(-20), subject: "CN=shop.example.org", issuer: "CN=Example Issuing CA",
      dnsNames: ["shop.example.org", "www.shop.example.org"], notBefore: inDays(-20), notAfter: inDays(240), fingerprint: "9f".repeat(32), keyType: "ECDSA P-256", chainLength: 2 },
    { id: "c0ffee00000000000000000000000002", name: "api-2026", createdAt: inDays(-78), subject: "CN=api.example.org", issuer: "CN=Example Issuing CA",
      dnsNames: ["api.example.org"], notBefore: inDays(-78), notAfter: inDays(12.5), fingerprint: "3c".repeat(32), keyType: "RSA 2048", chainLength: 2 },
  ],
}
const certUsedBy = (pid: string, id: string): string[] => db.cloud
  .filter((x) => x.type === "LOAD_BALANCER" && pid === "prj-aurora" && (x.data?.loadbalancer?.listeners ?? []).some((l: any) => (l.certificates ?? []).includes(id)))
  .map((x) => x.data?.loadbalancer?.name as string)
// Where a certificate is in service: a replaced one is being loaded for the first two reads after it.
const certLoading: Record<string, number> = {}
const certGeneration: Record<string, number> = {}
const certAnswer = (pid: string, c: MockCert) => {
  const usedBy = certUsedBy(pid, c.id)
  const generation = certGeneration[c.id] ?? 1
  const state: CertificatePlace["state"] = !generation ? "WAITING" : (certLoading[c.id] ?? 0) > 0 ? "UPDATING" : "CURRENT"
  if (state === "UPDATING") certLoading[c.id]--
  const r = c.revocation
  if (r?.state === "REVOKING") c.revocation = { ...r, state: "REVOKED", revokedAt: inDays(0) }
  else if (r?.state === "WAITING") { // for the new one, and then for the load balancers
    const waitsFor: CertificatePlace[] = generation <= r.generation ? [{ kind: "certificate", ref: c.id, name: "The new certificate", state: "WAITING" }]
      : state === "CURRENT" ? [] : usedBy.map((name) => ({ kind: "load-balancer", ref: name, name, state }))
    c.revocation = waitsFor.length ? { ...r, waitsFor } : { ...r, state: "REVOKED", waitsFor: undefined, revokedAt: inDays(0) }
  }
  const items = c.status === "WAITING" ? certItems(pid, c.acme?.names ?? []).filter((i) => i.state !== "READY") : []
  const revoked = (c.revocation?.state === "REVOKED" && c.revocation.generation >= generation) || undefined
  return { ...c, generation, revoked, usedBy, places: usedBy.map((name) => ({ kind: "load-balancer", ref: name, name, state })), items, ...hooks().__mockCertificates?.[c.name] }
}
// An order goes on at each read of the list: it waits for the customer's records, is with the authority, and is there. The read that finds
// the records right still says the old reason: it is what wakes the order.
const advance = (pid: string, c: MockCert) => {
  if (!c.acme || (c.status !== "ISSUING" && c.status !== "WAITING")) return
  const open = certItems(pid, c.acme.names).filter((i) => i.state !== "READY" && i.required !== false)
  if (!open.length && c.status === "WAITING" && !c.woken) return void (c.woken = true)
  Object.assign(c, { woken: false, status: open.length ? "WAITING" : "ISSUING", reason: open.length ? open[0].title : "The authority looks at the DNS record" })
  if (open.length || (c.reads = (c.reads ?? 0) + 1) < 3) return
  certGeneration[c.id] = (certGeneration[c.id] ?? 1) + 1
  certLoading[c.id] = 1
  Object.assign(c, { source: "acme", status: "ACTIVE", reason: undefined, reads: 0, renewAt: inDays(60), subject: `CN=${c.acme.names[0]}`, issuer: "CN=Example Issuing CA",
    public: c.acme.authority !== "test", dnsNames: c.acme.names, notBefore: inDays(0), notAfter: inDays(90), fingerprint: "e1".repeat(32), keyType: c.acme.keyType === "rsa-2048" ? "RSA 2048" : "ECDSA P-256", chainLength: 2 })
}
on("PUT /project/:pid/certificates/:certId", ({ params, opts }) => {
  const body = (opts.body ?? {}) as { certificate?: string; privateKey?: string; acceptLostNames?: boolean; generation?: number; acme?: MockCert["acme"] }
  const c = (certificates[params.pid] ?? []).find((x) => x.id === params.certId)
  if (!c) throw new ApiError(404, 404, "Certificate not found")
  if (body.acme) {
    const generation = certGeneration[c.id] ?? 1
    const lostNames = c.dnsNames.filter((n) => !body.acme!.names.includes(n))
    if (lostNames.length && !(body.acceptLostNames && body.generation === generation))
      throw new ApiError(409, 409, `The new certificate is not valid for ${lostNames.join(", ")}`, { lostNames, generation })
    Object.assign(c, { acme: body.acme, status: "ISSUING", reads: 0 })
    return { data: certAnswer(params.pid, c) }
  }
  if (!body.privateKey?.includes("PRIVATE KEY")) throw new ApiError(400, 400, "The private key is not PEM text with one key in it")
  const generation = certGeneration[c.id] ?? 1
  if (c.fingerprint === "5b".repeat(32)) { // the same files again: the load balancers are asked once more
    certLoading[c.id] = 2
    return { data: certAnswer(params.pid, c) }
  }
  // MIIBOTHER is somebody else, who adds a name while the first question about lost names is open.
  if (body.certificate?.includes("MIIBOTHER") && generation === 1 && body.acceptLostNames) {
    c.dnsNames = [...c.dnsNames, "added.example.org"]
    certGeneration[c.id] = 2
  }
  const now = certGeneration[c.id] ?? 1
  const next = [c.dnsNames[0]]
  const lostNames = c.dnsNames.filter((n) => !next.includes(n))
  if (lostNames.length && !(body.acceptLostNames && body.generation === now))
    throw new ApiError(409, 409, `The new certificate is not valid for ${lostNames.join(", ")}, which the one in use is`, { lostNames, generation: now })
  certGeneration[c.id] = now + 1
  // Files of the customer's: what the portal got before is an upload from now on.
  Object.assign(c, { source: undefined, acme: undefined, status: undefined, reason: undefined, renewAt: undefined, public: undefined, dnsNames: next, notBefore: inDays(-1), notAfter: inDays(89), fingerprint: "5b".repeat(32) })
  certLoading[c.id] = 2
  return { data: certAnswer(params.pid, c) }
})
on("GET /project/:pid/certificates", ({ params }) => ({
  data: (certificates[params.pid] ?? []).map((c) => { advance(params.pid, c); return certAnswer(params.pid, c) }),
}))
on("POST /project/:pid/certificates", ({ params, opts }) => {
  const body = (opts.body ?? {}) as { name?: string; certificate?: string; privateKey?: string; acme?: MockCert["acme"] }
  if (!/^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$/.test(body.name ?? "")) throw new ApiError(400, 400, "Certificate names use lowercase letters, digits and dashes, at most 32 characters")
  const refused = certificateHosts(body.acme?.names ?? []).map(notGiven).find(Boolean)
  if (refused) throw new ApiError(400, 400, refused)
  if (body.acme && !(certificates[params.pid] ?? []).some((c) => c.name === body.name)) {
    const never = "0001-01-01T00:00:00Z" // what the API says of a certificate without content
    const asked: MockCert = { id: db.nextId("cert"), name: body.name!, createdAt: inDays(0), source: "acme", status: "ISSUING", acme: body.acme,
      subject: "", issuer: "", dnsNames: [], notBefore: never, notAfter: never, fingerprint: "", keyType: "", chainLength: 0 }
    certGeneration[asked.id] = 0
    ;(certificates[params.pid] ??= []).unshift(asked)
    advance(params.pid, asked)
    return { data: certAnswer(params.pid, asked) }
  }
  if (!body.acme && !body.certificate?.includes("BEGIN CERTIFICATE")) throw new ApiError(400, 400, "The certificate is not PEM text: no BEGIN CERTIFICATE line was found")
  if (!body.acme && !body.privateKey?.includes("PRIVATE KEY")) throw new ApiError(400, 400, "The private key is not PEM text with one key in it")
  const list = (certificates[params.pid] ??= [])
  if (list.some((c) => c.name === body.name)) throw new ApiError(409, 409, `This project already has a certificate named ${body.name}`)
  const made: MockCert = {
    id: db.nextId("cert"), name: body.name!, createdAt: inDays(0), subject: "CN=new.example.org", issuer: "CN=Example Issuing CA",
    dnsNames: ["new.example.org"], notBefore: inDays(-1), notAfter: inDays(89), fingerprint: "7a".repeat(32), keyType: "RSA 2048", chainLength: 2,
  }
  list.unshift(made)
  return { data: { ...made, usedBy: [], places: [] } } // the answer of an upload holds what the certificate says, and no key
})
on("DELETE /project/:pid/certificates/:certId", ({ params }) => {
  const used = certUsedBy(params.pid, params.certId)
  if (used.length) throw new ApiError(409, 409, `This certificate is used by a listener of load balancer ${used.join(", ")}. Take it off the listener first`)
  certificates[params.pid] = (certificates[params.pid] ?? []).filter((c) => c.id !== params.certId)
  return { data: {} }
})
on("POST /project/:pid/certificates/:certId/renew", ({ params, opts }) => {
  const c = (certificates[params.pid] ?? []).find((x) => x.id === params.certId)
  if (!c) throw new ApiError(404, 404, "Certificate not found")
  const body = (opts.body ?? {}) as { revokeOld?: boolean; revokeNow?: boolean; generation?: number }
  ;(hooks().__mockRenewed ??= []).push(body)
  if (body.revokeOld || body.revokeNow) {
    const now = certGeneration[c.id] ?? 1
    const generation = body.generation ?? now
    c.revocation = { state: body.revokeNow ? "REVOKING" : "WAITING", generation, askedAt: inDays(0), revokeAt: inDays(body.revokeNow ? 0 : 1) }
    if (generation < now) return { data: certAnswer(params.pid, c) }
  }
  Object.assign(c, { status: "ISSUING", reads: 0 })
  return { data: certAnswer(params.pid, c) }
})

// --- What the site offers, and how a name is proved ---------------------------
const cfField = { name: "token", label: "API token", secret: true,
  help: "A token needs two rights at Cloudflare, for the domain it is for: Zone, DNS, Edit and Zone, Zone, Read. Make it for one domain alone. The Global API Key is not taken: it opens the whole account" }
const cloudflare: DnsProvider = {
  id: "cloudflare", name: "Cloudflare", zones: "list", writes: "values", levels: ["certificates", "records"],
  reach: "The token can change all DNS records in zones where it has DNS Edit permission.", proof: "fake", guide: "#cloudflare",
  fields: [{ ...cfField, kind: "line", max: 128, pattern: "^[A-Za-z0-9_-]{40,128}$" }],
}
const example: DnsProvider = {
  id: "example", name: "Example DNS", zones: "named", writes: "set", levels: ["certificates"],
  reach: "This key can delete every domain in the account.", proof: "live 2026-01-02", guide: "#example",
  fields: [
    { name: "zone", label: "Zone ID", secret: false, kind: "line", max: 8, pattern: "^[[:lower:]]+$", help: "Use the ID of one zone." },
    { name: "key", label: "Private key", secret: true, kind: "text", max: 32, help: "Paste both lines of the key." },
    { name: "region", label: "Region", secret: false, kind: "choice", optional: true, choices: ["east", "west"], help: "" },
  ],
}
function dnsProviders(): DnsProvider[] {
  switch (hooks().__mockDnsProviders) {
    case "legacy": return [{ id: "cloudflare", name: "Cloudflare", fields: [cfField] }]
    case "multiple": return [cloudflare, example]
    case "guarded": return [cloudflare, { ...example, writes: "guarded-set" }]
    default: return [cloudflare]
  }
}
on("GET /project/:pid/certificate-options", () => ({
  data: {
    providers: dnsProviders(),
    ...(hooks().__mockIssuing ? {
      authorities: [{ id: "letsencrypt", name: "Let's Encrypt", public: true }, { id: "test", name: "Test authority", public: false }],
      clusterAnnotation: "proxcloud.io/lb-certificate", clustersToUpdate: ["old-shop"],
    } : {}),
  },
}))
const GIVEN = "shop-3f9a1c.az1.apps.example.com"
const notGiven = (host: string) => (host.endsWith("apps.example.com") && host !== GIVEN
  ? `${host} is not the name of a server or load balancer of this project. Names below apps.example.com are given out by this cloud, and a certificate is for exactly the name that one of yours has` : undefined)
const alias = (host: string) => [{ label: "Name", value: `_acme-challenge.${host}` }, { label: "Type", value: "CNAME" }, { label: "Target", value: "k3v9q1.acme.apps.example.com" }]
function certItems(pid: string, names: string[], authority = "letsencrypt"): TodoItem[] {
  return certificateHosts(names).filter((h) => h !== "quiet.example.org").map((host): TodoItem => {
    const item = { id: `_acme-challenge.${host}`, required: true, checkedAt: inDays(0) }
    if (host === "busy.example.org" && authority === "letsencrypt") return { ...item, kind: "certificate", state: "WAITING", title: "The weekly limit of example.org is used", message: "Expected 27 December, about 14:00" }
    if (host.endsWith("example.org")) return { ...item, kind: "dns", state: "READY", title: `${host}: nothing to do`, message: "example.org is a DNS zone of this project. The portal writes the record there and removes it again" }
    if (notGiven(host)) return { ...item, kind: "dns", state: "CONFLICT", title: notGiven(host)! }
    if (host === GIVEN) return names.includes(`*.${host}`) ? { ...item, kind: "dns", state: "CONFLICT", title: `A name this cloud gives is good for itself alone, so there is no certificate for *.${host}. Take that one out` }
      : { ...item, kind: "dns", state: "READY", title: `${host}: nothing to do`, message: "This cloud gave the name to this project, and writes the record itself" }
    if (host.endsWith("example.net") && !hooks().__mockRecordsRight) {
      const token = tokensOf(pid).find((t) => !t.readonly && t.zones.some((z) => z.name === "example.net"))
      if (!token) return { ...item, kind: "dns-credential", state: "WAITING", title: `No DNS token of this project reaches the domain of ${host}`, message: `Connect it with a token from ${dnsProviders().map((p) => p.name).join(" or ")}.` }
      const withoutToken = ". To do without the token, add the CNAME record shown here. Once the portal verifies the CNAME, this name no longer needs the token. Delete the token only if no other name or connected zone uses it"
      if (!token.zones.some((z) => z.editable && z.provedFor === item.id)) return { ...item, kind: "dns-token", state: "WAITING", required: false, values: alias(host),
        title: `No saved proof that DNS token ${token.name} can write to ${item.id}`, message: "The token sees example.net. The order will try to write this record" + withoutToken }
      return { ...item, kind: "dns-token", state: "READY", title: `${host}: nothing to do`, values: alias(host),
        message: "The portal writes the record with a DNS token" + withoutToken }
    }
    if (host === "idle.example.info" && !hooks().__mockRecordsRight) return { ...item, kind: "cname", state: "WAITING", title: "example.info is a DNS zone of this project, but the domain does not use its name servers", values: alias(host),
      message: "Where the domain is registered, set the name servers ns1.example.com in place of ns.example.net. The portal then goes on by itself. Or leave them, and add the record shown here once, where the DNS of the domain is now" }
    return hooks().__mockRecordsRight ? { ...item, kind: "dns", state: "READY", title: `${host}: nothing to do`, message: "The CNAME record is right. Leave it there: the portal proves the name with it at each renewal too" } : {
      ...item, kind: "cname", state: "WAITING", title: `Add one CNAME record for ${host}, once`,
      message: "Add it where the DNS of the domain is. It is for the certificate alone: website and mail stay where they are, and the portal then proves the name itself, at each renewal too",
      values: alias(host),
    }
  })
}
on("POST /project/:pid/certificates/check", ({ params, opts }) => {
  const { names, authority } = opts.body as { names: string[]; authority?: string }
  return { data: certItems(params.pid, names, authority) }
})

// --- DNS tokens ---------------------------------------------------------------
const dnsTokens: Record<string, (DnsToken & { readonly?: boolean })[]> = {}
const tokensOf = (pid: string) => (dnsTokens[pid] ??= structuredClone(hooks().__mockDnsTokens ?? []))
const tokenZones = (token: string, provider: string): DnsToken["zones"] => {
  if (token.includes("refused")) throw new ApiError(400, 400, `${provider} refuses this token`)
  return [...(token.includes("elsewhere") ? [] : ["example.net"]), ...(/wide|elsewhere/.test(token) ? ["example.edu"] : [])].map((name) => ({ name, zoneId: `zone-${name}`, active: true, editable: false }))
}
const tokenOf = (pid: string, id: string) => {
  const t = tokensOf(pid).find((x) => x.id === id)
  if (!t) throw new ApiError(404, 404, "DNS token not found")
  return t
}
// A copy: the page would take an object it has already for unchanged.
on("GET /project/:pid/dns-credentials", ({ params }) => ({ data: structuredClone(tokensOf(params.pid)) }))
// Check the request shape without retaining the credential or returning a field.
type TokenBody = { provider?: string; fields?: Record<string, string>; token?: string }
function tokenData(id: string, { fields, token }: TokenBody) {
  const provider = dnsProviders().find((p) => p.id === id)
  if (!provider) throw new ApiError(400, 400, "Unknown DNS provider")
  if (provider.levels) {
    if (token !== undefined || !fields || Object.keys(fields).some((k) => !provider.fields.some((f) => f.name === k)))
      throw new ApiError(400, 400, "Invalid DNS credential fields")
    for (const f of provider.fields) {
      if (f.optional && !(f.name in fields)) continue
      if (!fields[f.name] || (f.choices && !f.choices.includes(fields[f.name]))) throw new ApiError(400, 400, `Invalid ${f.label}`)
    }
    // The API evaluates Go patterns, including the POSIX class in the example zone ID.
    if (id === "example" && !/^[a-z]+$/.test(fields.zone)) throw new ApiError(400, 400, "Missing or invalid field: zone")
    if (id === "cloudflare" && !/^[A-Za-z0-9_-]{40,128}$/.test(fields.token)) throw new ApiError(400, 400, "Invalid field token. This is not a Cloudflare API token")
    token = id === "example" ? fields.key : fields.token
  }
  if (!token || (id === "example" && !token.includes("\n"))) throw new ApiError(400, 400, "Invalid token")
  return { levels: provider.levels, zones: tokenZones(token, provider.name), readonly: token.includes("readonly") }
}
on("POST /project/:pid/dns-credentials", ({ params, opts }) => {
  const body = opts.body as TokenBody & { name: string; provider: string }
  const made = { id: db.nextId("dns"), name: body.name, provider: body.provider, createdAt: inDays(0), checkedAt: inDays(0), ...tokenData(body.provider, body) }
  tokensOf(params.pid).unshift(made)
  return { data: made }
})
on("PUT /project/:pid/dns-credentials/:id", ({ params, opts }) => {
  const t = tokenOf(params.pid, params.id)
  const body = opts.body as TokenBody
  if (body.provider) throw new ApiError(400, 400, "Replacement cannot set a provider")
  return { data: Object.assign(t, tokenData(t.provider, body)) }
})
on("POST /project/:pid/dns-credentials/:id/check", ({ params, opts }) => {
  const t = tokenOf(params.pid, params.id)
  const { name } = (opts.body ?? {}) as { name?: string }
  if (!name) return { data: { ...t, check: { ok: true, message: `${dnsProviders().find((p) => p.id === t.provider)?.name ?? t.provider} accepts this token. Whether it may write is proved for one name at a time` } } }
  const zone = t.zones.find((z) => name === z.name || name.endsWith(`.${z.name}`))
  if (!zone || t.readonly) return { data: { ...t, check: { ok: false, zone: zone?.name, message: `This token may not change records of ${zone?.name ?? name}` } } }
  zone.editable = true
  zone.provedFor = `_acme-challenge.${name}`
  return { data: { ...t, check: { ok: true, zone: zone.name, record: zone.provedFor, message: `Writing proved for ${zone.provedFor}` } } }
})
on("DELETE /project/:pid/dns-credentials/:id", ({ params }) => {
  const gone = tokenOf(params.pid, params.id)
  dnsTokens[params.pid] = tokensOf(params.pid).filter((t) => t !== gone)
  return { data: { id: params.id, leftover: [] } }
})
