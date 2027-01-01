import { Link } from "react-router-dom"
import { AppWindow } from "lucide-react"
import { Breadcrumb, BreadcrumbItem, BreadcrumbLink, BreadcrumbList, BreadcrumbPage, BreadcrumbSeparator } from "@/components/ui/breadcrumb"
import { useProjectId } from "@/lib/hooks"
import type { Location } from "@/lib/types"
import type { AppOffer } from "./apps"

// As an image a script in the SVG does not run.
export const AppIcon = ({ icon }: { icon?: string }) => icon
  ? <img src={`data:image/svg+xml;base64,${icon}`} alt="" className="size-8" />
  : <AppWindow className="size-8 text-muted-foreground" strokeWidth={1.5} aria-hidden="true" />

// The locations that cannot take the app, each with the reason.
export function WhyNot({ offer, places }: { offer: AppOffer; places?: Location[] }) {
  const closed = offer.locations.filter((l) => !l.ready)
  if (!offer.locations.length) return <p className="text-sm text-muted-foreground">This project has no location for servers.</p>
  if (!closed.length) return null
  return (
    <ul className="grid gap-1 text-sm text-muted-foreground">
      {closed.map((l) => <li key={l.serviceId}>Not available in {places?.find((p) => p.serviceId === l.serviceId)?.displayName ?? l.serviceId}: {l.why}</li>)}
    </ul>
  )
}

export function AppCrumbs({ page }: { page: string }) {
  return (
    <Breadcrumb>
      <BreadcrumbList>
        <BreadcrumbItem><BreadcrumbLink asChild><Link to={`/p/${useProjectId()}/apps`}>Apps</Link></BreadcrumbLink></BreadcrumbItem>
        <BreadcrumbSeparator />
        <BreadcrumbItem><BreadcrumbPage>{page}</BreadcrumbPage></BreadcrumbItem>
      </BreadcrumbList>
    </Breadcrumb>
  )
}
