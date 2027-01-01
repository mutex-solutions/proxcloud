// Reverse DNS: one network that is on, one that is off and one with private addresses; open requests; a zone that waits
// and one that is live. A /26 is a block with an address that gives no clear answer.
import { ApiError } from "@/lib/api"
import { on } from "../router"

type Doc = Record<string, any>
const base = "/admin/reverse-dns"
const ago = (hours: number) => new Date(Date.now() - hours * 3600e3).toISOString()
const fail = (status: number, message: string, details?: Doc) => new ApiError(status, status, message, details)

const dnsServers = [{ id: "svc-dns-01", name: "Site DNS" }]
const networks: Doc[] = [
  { serviceId: "svc-proxmox-01", serviceName: "pve-fra1", networkId: "net-ext-01", name: "Internet", cidr: "203.0.113.0/24", on: true, dnsServiceId: "svc-dns-01", names: 4, eligible: true },
  { serviceId: "svc-proxmox-01", serviceName: "pve-fra1", networkId: "net-ext-02", name: "Second uplink", cidr: "198.51.100.0/24", on: false, dnsServiceId: "", names: 0, eligible: true },
  { serviceId: "svc-proxmox-01", serviceName: "pve-fra1", networkId: "net-lab", name: "Lab", cidr: "10.20.0.0/24", on: false, dnsServiceId: "", names: 0, eligible: false },
]
const requests: Doc[] = [
  {
    zone: "113.0.203.in-addr.arpa", contact: "hostmaster@provider.example", nameServers: ["ns1.provider.example", "ns2.provider.example"],
    text: "Hello,\n\nplease change the reverse DNS (PTR) of these addresses:\n\n203.0.113.7    set to    mail.example.org\n203.0.113.9    remove    old.example.net\n\nZone: 113.0.203.in-addr.arpa\n",
    requests: [
      { id: "svc-proxmox-01/203.0.113.7", revision: 3, ip: "203.0.113.7", action: "SET", name: "mail.example.org", current: ["host-7.provider.example"], reverseName: "7.113.0.203.in-addr.arpa", projectId: "prj-0001", projectName: "Web shop", since: ago(30) },
      { id: "svc-proxmox-01/203.0.113.9", revision: 5, ip: "203.0.113.9", action: "REMOVE", name: "old.example.net", current: ["old.example.net"], reverseName: "9.113.0.203.in-addr.arpa", since: ago(50) },
    ],
  },
  {
    zone: "", contact: "", nameServers: null,
    text: "Hello,\n\nplease change the reverse DNS (PTR) of these addresses:\n\n203.0.113.20    set to    www.example.org\n",
    requests: [{ id: "svc-proxmox-01/203.0.113.20", revision: 1, ip: "203.0.113.20", action: "SET", name: "www.example.org", current: null, reverseName: "20.113.0.203.in-addr.arpa", projectId: "prj-0002", projectName: "Blog", since: ago(60), askedAt: ago(50) }],
  },
]

const span = (block: string) => {
  const [ip, bits] = block.split("/")
  const o = ip.split(".").map(Number), size = 2 ** (32 - Number(bits))
  return { net: o.slice(0, 3).join("."), first: o[3], size }
}
function zone(block: string, name: string, more: Doc): Doc {
  const { net, first, size } = span(block)
  const at = Array.from({ length: size }, (_, i) => first + i)
  const lines = size === 256 ? [`${name}. NS ns1.cloud.example.`]
    : [`${name.split(".")[0]} NS ns1.cloud.example.`, ...at.map((n) => `${n} CNAME ${n}.${name}.`)]
  return {
    id: block.replace("/", "-"), serviceId: "svc-proxmox-01", networkId: "net-ext-01", block, zone: name, dnsServiceId: "svc-dns-01", dnsServiceName: "Site DNS",
    state: "WAITING", delegated: 0, total: size, message: "", createdAt: ago(72), lines,
    text: `Hello,\n\nplease delegate the reverse DNS of ${block} to our name server ns1.cloud.example.\n`,
    names: [{ ip: `${net}.${first + 1}`, names: ["gw.cloud.example"] }, { ip: `${net}.${first + 2}`, names: ["mail.example.com", "smtp.example.com"], projectId: "prj-0001", projectName: "Web shop" }],
    ...more,
  }
}
let zones: Doc[] = [
  zone("203.0.113.128/27", "128-159.113.0.203.in-addr.arpa", { delegated: 30, checkedAt: ago(0.1), message: "203.0.113.140 and 203.0.113.141 still lead to ns1.provider.example." }),
  zone("203.0.113.192/27", "192-223.113.0.203.in-addr.arpa", { state: "LIVE", delegated: 32, checkedAt: ago(0.5), liveAt: ago(24) }),
]
const unclear = (b: Doc) => b.block.endsWith("/26") ? [{ ip: b.block.replace(/\d+\/26$/, "70"), message: "ns2.provider.example gave no answer" }] : []
const findZone = (id: string) => zones.find((z) => z.id === id) ?? (() => { throw fail(404, "Reverse zone not found.") })()

on(`GET ${base}/networks`, () => ({ data: structuredClone({ networks, dnsServers }) }))
on(`PUT ${base}/networks/:serviceId/:networkId`, ({ params, opts }) => {
  const n = networks.find((x) => x.serviceId === params.serviceId && x.networkId === params.networkId)
  if (!n) throw fail(404, "Public network not found.")
  const { on: want, dnsServiceId } = opts.body as Doc
  if (want && !n.eligible) throw fail(400, "Addresses of this network are private, so public DNS servers know no names for them. Choose a public address range.")
  return { data: structuredClone(Object.assign(n, { on: want, dnsServiceId })) }
})
on(`GET ${base}/requests`, () => ({ data: structuredClone(requests) }))
on(`POST ${base}/requests/asked`, ({ opts }) => {
  const ids = (opts.body as Doc).ids as Doc[]
  const marked = requests.flatMap((g) => g.requests as Doc[]).filter((r) => ids.some((i) => i.id === r.id && i.revision === r.revision))
  for (const r of marked) r.askedAt = ago(0)
  return { data: marked.map(({ id, revision, askedAt }) => ({ id, revision, askedAt })) }
})
on(`GET ${base}/zones`, () => ({ data: structuredClone(zones) }))
on(`POST ${base}/zones/check`, ({ opts }) => {
  const b = opts.body as Doc, z = zone(b.block, b.zone, {})
  return { data: {
    holder: { zone: "113.0.203.in-addr.arpa", contact: "hostmaster@provider.example", nameServers: ["ns1.provider.example", "ns2.provider.example"], here: false },
    names: z.names, incomplete: unclear(b), text: z.text, lines: z.lines,
  } }
})
on(`POST ${base}/zones`, ({ opts }) => {
  const b = opts.body as Doc, incomplete = unclear(b)
  if (incomplete.length) throw fail(409, "Not every address of the block gave a clear answer. Nothing was made.", { incomplete })
  const z = zone(b.block, b.zone, { createdAt: ago(0) })
  zones.push(z)
  return { data: structuredClone(z) }
})
on(`POST ${base}/zones/:id/check`, ({ params }) => ({ data: structuredClone(Object.assign(findZone(params.id), { checkedAt: ago(0) })) }))
on(`DELETE ${base}/zones/:id`, ({ params }) => {
  const z = findZone(params.id)
  if (z.delegated) throw fail(409, `The block ${z.block} is still delegated to this DNS server. Ask your provider to take the delegation back first.`)
  zones = zones.filter((x) => x !== z)
  return { data: undefined }
})
