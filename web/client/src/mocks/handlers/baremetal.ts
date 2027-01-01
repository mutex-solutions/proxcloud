// Rented physical servers of prj-aurora. An installation and a return go one step on at each read of the list or the
// server, and a power request ends at the next one. Every other project is not approved.
import { ApiError } from "@/lib/api"
import type { BareMetalOffers, BareMetalOrder, BareMetalServer, PowerAction } from "@/lib/baremetal"
import { on } from "../router"

const servers: BareMetalServer[] = [{
  id: "bm-db-01", name: "metal-db-01", state: "delivered", power: "on", class: "metal-m", image: "ubuntu-24-04", networkId: "net-priv-1",
  keyName: "ops-key", ip: "10.0.0.40", gateway: "10.0.0.1", cidr: "10.0.0.0/24",
  createdAt: "2026-11-02T09:00:00Z", deliveredAt: "2026-11-02T09:26:00Z",
}]
const offers: Omit<BareMetalOffers, "used"> = {
  classes: [
    { id: "metal-m", name: "Metal M", vcpus: 32, ramMb: 131072, diskGb: 1920, available: true, currency: "USD", monthlyPrice: 249 },
    { id: "metal-l", name: "Metal L", vcpus: 64, ramMb: 262144, diskGb: 3840, available: false, currency: "USD", monthlyPrice: 459 },
  ],
  images: [{ id: "ubuntu-24-04", name: "Ubuntu 24.04" }, { id: "debian-13", name: "Debian 13", gpu: true }],
  networks: [{ id: "net-priv-1", name: "net-private", cidr: "10.0.0.0/24" }],
  limit: 3,
}
const rented = () => servers.filter((s) => s.state !== "returned")
const STEPS = { installing: ["checking", "writing_image", "connecting", "starting"], returning: ["disconnecting", "erasing"] }

function advance(s: BareMetalServer) {
  if (s.operation) Object.assign(s, { power: s.operation === "off" ? "off" : "on", operation: undefined })
  if (s.state !== "installing" && s.state !== "returning") return
  const steps = STEPS[s.state]
  s.step = steps[steps.indexOf(s.step ?? "") + 1]
  if (s.step) return
  if (s.state === "installing") Object.assign(s, { state: "delivered", power: "on", deliveredAt: new Date().toISOString() })
  else s.state = "returned"
}
function find(pid: string, id: string) {
  const s = pid === "prj-aurora" ? servers.find((x) => x.id === id) : undefined
  if (!s) throw new ApiError(404, 404, "The physical server was not found")
  return s
}

on("GET /project/:pid/baremetal/offers", ({ params }) => {
  if (params.pid !== "prj-aurora") throw new ApiError(403, 403, "This project is not approved for physical servers. Ask your platform operator")
  return { data: { ...offers, used: rented().length } }
})
on("GET /project/:pid/baremetal", ({ params }) => {
  if (params.pid !== "prj-aurora") return { data: [] }
  const data = rented().map((s) => ({ ...s }))
  rented().forEach(advance)
  return { data }
})
on("GET /project/:pid/baremetal/:server", ({ params }) => {
  const s = find(params.pid, params.server)
  const data = { ...s }
  advance(s)
  return { data }
})
on("POST /project/:pid/baremetal", ({ params, opts }) => {
  if (params.pid !== "prj-aurora") throw new ApiError(403, 403, "This project is not approved for physical servers. Ask your platform operator")
  if (!opts.headers?.["Idempotency-Key"]) throw new ApiError(400, 400, "An order needs an Idempotency-Key")
  if (rented().length >= offers.limit) throw new ApiError(409, 409, "This project rents as many physical servers as it may. Return one, or ask your platform operator for more")
  const { sshPublicKey: _, ...body } = opts.body as BareMetalOrder
  const n = servers.length + 1
  const s: BareMetalServer = { ...body, id: `bm-${n}`, state: "installing", step: "checking", ip: `10.0.0.${39 + n}`, gateway: "10.0.0.1", cidr: "10.0.0.0/24", createdAt: new Date().toISOString() }
  servers.unshift(s)
  return { data: { ...s } }
})
on("POST /project/:pid/baremetal/:server/power", ({ params, opts }) => {
  const s = find(params.pid, params.server)
  if (s.state !== "delivered") throw new ApiError(409, 409, "Only a delivered server without a fault can be switched")
  s.operation = (opts.body as { action: PowerAction }).action
  return { data: { ...s } }
})
on("DELETE /project/:pid/baremetal/:server", ({ params, query }) => {
  const s = find(params.pid, params.server)
  if (query.get("name") !== s.name) throw new ApiError(400, 400, "Confirm the return with the name of the server in ?name=. It erases every disk and cannot be undone")
  if (rented().includes(s) && s.state !== "returning") Object.assign(s, { state: "returning", step: "disconnecting", power: undefined, operation: undefined, returnedAt: new Date().toISOString() })
  return { data: { ...s } }
})
