import { ApiError } from "@/lib/api"
import type { CloudResource } from "@/lib/types"

export function isPeeringConflict(error: unknown): error is ApiError {
  return error instanceof ApiError && error.status === 409 && error.message.startsWith("Network is connected to another network (peering ")
}

export function networkName(r: CloudResource): string {
  return (r.data?.networkName as string) || (r.data?.network?.name as string) || r.name || r.id
}
export function isCustomerGatewayNetwork(r: CloudResource | undefined): boolean {
  return r?.data?.network?.gatewayMode === "customer"
}

export const ownGatewayGuide = "/docs/guides/networks#own-gateway"

export function networkStatus(r: CloudResource): string | undefined {
  return (r.data?.network?.status as string) ?? r.status
}
// A private (own) network — not a shared or router:external cloud network. When the external-network
// picker is hidden (publicNetworksVisible=false), the Networks page + create-server network step show
// only these; external/shared pools stay in the FIP/router pickers.
export function isPrivateNetwork(r: CloudResource): boolean {
  const net = (r.data?.network ?? {}) as Record<string, unknown>
  return !net.shared && !net["router:external"]
}
