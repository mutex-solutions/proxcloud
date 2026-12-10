import { TriangleAlert } from "lucide-react"
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert"
import { timeAgo } from "@/lib/format"
import { useFirewallNotEnforcing } from "@/lib/hooks"

// The banner of the security group and server pages while the site's firewall is not enforcing.
export function FirewallNotEnforcingBanner({ pid }: { pid: string }) {
  const off = useFirewallNotEnforcing(pid)
  if (!off) return null
  return (
    <Alert className="mb-4" data-testid="firewall-not-enforcing">
      <TriangleAlert aria-hidden="true" />
      <AlertTitle>This site's firewall is not enforcing</AlertTitle>
      <AlertDescription>
        <p>
          Proxmox applies no security group rule and no outbound filter of a server here right now: traffic they
          should stop reaches your servers. Servers and groups can still be changed, and the rules apply again once
          the firewall is back. Ask your operator.
        </p>
        <p>Last checked {timeAgo(off.at)}.</p>
      </AlertDescription>
    </Alert>
  )
}
