import type { ServerMediaView } from "@/lib/server-media"
import type { CloudResource } from "@/lib/types"

export function GuestInstallNetwork({ server }: { server: CloudResource }) {
  const media = server.data?.server as ServerMediaView | undefined
  if (media?.source?.type !== "media") return null
  const settings = media.guestInstallNetwork ?? []
  return <section id="guest-install-network" aria-label="Guest network setup" className="grid gap-2 rounded-md border p-3 text-sm">
    <h2 className="font-semibold">Set these in the guest</h2>
    <p className="text-muted-foreground">Some installers need internet access to download packages. Match each adapter by MAC address and choose DHCP or enter the reserved settings in the installer. A reservation does not mean the guest has applied it.</p>
    {settings.length > 0 ? <ul className="divide-y">
      {settings.map(({ slot, role, mac, mode, address, prefix, gateway, dns, mtu }) => <li key={slot} className="grid gap-1 py-2">
        <h3 className="font-medium">{role === "public" ? "Public" : "Private"} adapter <code>{slot}</code></h3>
        <dl className="grid grid-cols-[max-content_minmax(0,1fr)] gap-x-4 gap-y-1">
          {mac && <><dt>MAC address</dt><dd><code>{mac}</code></dd></>}
          {mode === "static" ? <>
            <dt>Reserved address / prefix</dt><dd><code>{address}/{prefix}</code></dd>
            <dt>Gateway</dt><dd>{gateway ? <code>{gateway}</code> : "None configured"}</dd>
            {!!dns?.length && <><dt>DNS</dt><dd className="break-words"><code>{dns.join(", ")}</code></dd></>}
          </> : <><dt>Addressing</dt><dd>{mode === "dhcp" ? "DHCP" : "Not known"}</dd></>}
          {mtu != null && <><dt>MTU</dt><dd>{mtu}</dd></>}
        </dl>
      </li>)}
    </ul> : <p className="text-muted-foreground">Network settings are not available yet. Refresh the server to try again.</p>}
  </section>
}
