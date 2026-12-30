import type { CloudResource } from "@/lib/types"
import { serverAddresses } from "./serverFields"

export function GuestInstallNetwork({ server }: { server: CloudResource }) {
  if (server.data?.server?.addressMode !== "reserved") return null
  const addresses = serverAddresses(server)
  return <section aria-label="Guest network setup" className="grid gap-2 rounded-md border p-3 text-sm">
    <h2 className="font-semibold">Set these in the guest</h2>
    <p className="text-muted-foreground">Reserved addresses are not configured automatically. Some installers need the internet to download packages; enter the network settings in the installer first.</p>
    {addresses.length > 0 && <ul className="flex flex-wrap gap-x-5 gap-y-1">
      {addresses.map(({ addr, public: isPublic, network }) => <li key={`${network}/${addr}`}>{isPublic ? "Public" : "Private"}: <code>{addr}</code></li>)}
    </ul>}
  </section>
}
