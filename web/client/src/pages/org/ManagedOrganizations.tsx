import { Link } from "react-router-dom"
import { useProjects } from "@/lib/hooks"
import type { Organization } from "@/lib/types"
import { useAccessLists } from "./useAccessLists"
import { useOrganizations } from "./useOrg"

function AccessLink({ org }: { org: Organization }) {
  const lists = useAccessLists("", org)
  if (!lists.managesOrg || !(lists.organization || lists.groups)) return null
  return (
    <p className="mt-4 border px-3 py-2 text-sm text-muted-foreground">
      You manage the members of {org.name || org.id}.{" "}
      <Link to={`/organizations/${encodeURIComponent(org.id)}/access`} className="text-foreground underline underline-offset-4">Access and groups</Link>
    </p>
  )
}

// The way to access and groups of the organizations in which the person sees no project: the pages of those are under one.
export function ManagedOrganizations() {
  // The start page shows this beside its own error: asking again on mount would put that page back to loading, for ever.
  const orgs = useOrganizations({ retryOnMount: false })
  const projects = useProjects({ retryOnMount: false })
  if (!projects.data || projects.error || orgs.error) return null
  return orgs.data?.filter((o) => o.access && !projects.data.some((p) => p.organizationId === o.id)).map((o) => <AccessLink key={o.id} org={o} />)
}
