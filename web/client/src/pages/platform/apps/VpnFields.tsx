import { CopyButton } from "@/components/detail-list"
import type { Location } from "@/lib/types"
import { WhyNot } from "./AppParts"
import { FIELD, VPN, VPN_LABELS, type AppOffer, type ShownField, type VpnCheck } from "./apps"

export function VpnWays({ offers, places, selected, canUseHeadscale, onSelect }: {
  offers: AppOffer[]; places?: Location[]; selected?: string; canUseHeadscale?: boolean; onSelect: (name: string) => void
}) {
  return (
    <fieldset className="mb-5 grid gap-3">
      <legend className="mb-2 font-semibold">VPN type</legend>
      {VPN.map((name) => {
        const offer = offers.find((o) => o.name === name)
        const denied = name === "vpn-headscale" && canUseHeadscale === false
        return (
          <div key={name} className="grid gap-1 border p-3 text-sm">
            <label className="flex items-center gap-2 font-medium">
              <input type="radio" name="vpn-way" value={name} checked={selected === name}
                disabled={denied || !offer?.locations.some((l) => l.ready)} aria-describedby={`${name}-help`} onChange={() => onSelect(name)} />
              {VPN_LABELS[name]}
            </label>
            <p id={`${name}-help`} className="text-muted-foreground">{name === "vpn-tailscale"
              ? "Tailscale runs sign-in and coordination. You pay for a private VM; no public address or DNS is needed. Tailscale may charge separately."
              : "Your VM runs sign-in and coordination. You pay for the VM, public IPv4 and ordinary public traffic. Requires public DNS and a certificate. There is no backup: if the VM is lost or deleted, its devices and policy are lost."}
              {!offer ? " Your operator has not enabled this option." : denied ? " This option also needs cloud resource API access." : ""}</p>
            {offer && <WhyNot offer={offer} places={places} />}
          </div>
        )
      })}
      <p className="text-sm text-muted-foreground">Switching VPN types requires a new install and reconnecting clients. Deleting the old VPN immediately cuts off access through it.</p>
    </fieldset>
  )
}

export function VpnNetworks({ field, check, problem, onChange }: {
  field: ShownField; check?: VpnCheck; problem?: string; onChange: (ids: string[]) => void
}) {
  const options = check?.networks ?? []
  const selected = Array.isArray(field.value) ? field.value as string[] : []
  const missing = selected.filter((id) => !options.some((n) => n.id === id))
  const id = FIELD + field.key
  return (
    <fieldset id={options.length ? undefined : id} tabIndex={options.length ? undefined : -1}
      aria-describedby={`${id}-help${problem ? ` ${id}-problem` : ""}`} className="grid gap-2 text-sm">
      <legend className="mb-2 font-medium">{field.label}</legend>
      <p id={`${id}-help`} className="text-xs text-muted-foreground">{field.help || "Choose the networks to advertise. On a Simple network, only workloads on the VPN’s node are reachable."}</p>
      {options.length ? options.map((n, i) => (
        <label key={n.id} className="flex items-start gap-2">
          <input id={i === 0 ? id : undefined} type="checkbox" className="mt-1" checked={selected.includes(n.id)}
            disabled={selected.length >= 16 && !selected.includes(n.id)}
            onChange={(e) => onChange(e.target.checked ? [...selected, n.id] : selected.filter((v) => v !== n.id))} />
          <span>{n.name}<span className="block font-mono text-xs text-muted-foreground">{n.cidrs.join(", ")}</span></span>
        </label>
      )) : <p className="text-muted-foreground">{check ? "No target network is available for this attachment." : "Target networks appear after the attachment is checked."}</p>}
      {!!missing.length && check && <button type="button" className="w-fit underline" onClick={() => onChange(selected.filter((id) => !missing.includes(id)))}>Remove unavailable selections</button>}
      {problem && <p id={`${id}-problem`} className="text-xs text-destructive-text">{problem}</p>}
      {!!check?.strandedNodes?.length && <p role="status">Workloads on these nodes will not be reachable: {check.strandedNodes.join(", ")}.</p>}
    </fieldset>
  )
}

// uri: from the last check of the host name that is in the form now.
export const RedirectAddress = ({ uri }: { uri?: string }) => (
  <div role="group" aria-label="Redirect address" className="grid min-w-0 gap-1 text-sm">
    <p className="font-medium">Redirect address</p>
    {uri ? <p className="flex items-start gap-2"><code className="min-w-0 wrap-anywhere">{uri}</code><CopyButton value={uri} label="redirect address" /></p>
      : <p className="text-muted-foreground">It appears after your hostname is checked.</p>}
    <p className="text-xs text-muted-foreground">Register exactly this address at your provider.</p>
  </div>
)

export function PreparedRule({ check }: { check?: VpnCheck }) {
  const rule = check?.autoApproverRule
  return (
    <div className="grid min-w-0 gap-2 text-sm">
      <p>Before the first advertisement, merge this rule into your existing tailnet policy. Do not replace the policy. For an auth key, assign <code>tag:proxcloud</code>. Adding the rule later does not approve pending routes.</p>
      {rule ? <div className="flex items-start gap-2"><pre className="min-w-0 flex-1 whitespace-pre-wrap wrap-anywhere border p-2 text-xs">{rule}</pre><CopyButton value={rule} label="prepared tailnet rule" /></div>
        : <p className="text-muted-foreground">The rule appears after the location is checked.</p>}
    </div>
  )
}
