import type { ProjectService } from "@/lib/types"

export function MaintenanceAccess({ access }: { access?: ProjectService["platform_access"] }) {
  if (!access?.cidrs.length) return null
  return (
    <p className="break-words text-xs text-muted-foreground">
      ProxCloud maintenance access: {access.cidrs.join(", ")}. {access.reason}
    </p>
  )
}
