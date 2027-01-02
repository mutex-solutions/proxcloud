import { useMemo } from "react"
import { Link, useNavigate } from "react-router-dom"
import type { ColumnDef } from "@tanstack/react-table"
import { PageHeader } from "@/components/layout/PageHeader"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { LoadError } from "@/components/load-error"
import { StatusBadge } from "@/components/status-badge"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { timeAgo } from "@/lib/format"
import { useLocations, useProjectId } from "@/lib/hooks"
import type { CloudResource } from "@/lib/types"
import { MANAGE, VPN, VPN_LABELS, appOf, isVpn, useAppOffers, useAppRight, useAppRows, vpnOffers } from "./apps"
import { AppIcon, WhyNot } from "./AppParts"

export default function AppsPage() {
  const pid = useProjectId()
  const navigate = useNavigate()
  const offers = useAppOffers(pid)
  const rows = useAppRows(pid, true)
  const places = useLocations(pid).data
  const canManage = useAppRight(pid, "manage")
  const orderedVpn = vpnOffers(offers.data?.apps ?? [])
  const hasVpn = orderedVpn.length > 0 || rows.data?.some((r) => isVpn(appOf(r).app))
  const ordinary = (offers.data?.apps ?? []).filter((o) => !orderedVpn.includes(o))
  const columns = useMemo<ColumnDef<CloudResource, any>[]>(() => [
    {
      id: "name", accessorFn: (r) => appOf(r).name, header: sortableHeader("Name"),
      cell: ({ row, getValue }) => (
        <Link className="inline-block py-1 font-medium hover:underline" to={`/p/${pid}/apps/${row.original.id}`} onClick={(e) => e.stopPropagation()}>{getValue()}</Link>
      ),
    },
    { id: "app", accessorFn: (r) => `${appOf(r).title} ${appOf(r).version}`, header: sortableHeader("App") },
    { id: "status", accessorFn: (r) => appOf(r).status, header: sortableHeader("Status"), cell: ({ getValue }) => <StatusBadge status={getValue()} /> },
    { id: "location", accessorFn: (r) => places?.find((p) => p.serviceId === r.serviceId)?.displayName ?? r.region ?? "—", header: "Location" },
    { id: "created", accessorFn: (r) => r.createdAt ?? "", header: sortableHeader("Installed"), cell: ({ getValue }) => <span className="text-sm text-muted-foreground">{timeAgo(getValue())}</span> },
  ], [pid, places])

  return (
    <>
      <PageHeader title="Apps" eyebrow="Platform" description="Ready-made software on a server of your own, set up for you." />
      <section aria-labelledby="apps-installed" className="mb-8">
        <h2 id="apps-installed" className="mb-3 text-base font-semibold">Installed</h2>
        {rows.data?.length === 0 ? (
          <p className="border border-dashed p-6 text-center text-sm text-muted-foreground">No app is installed in this project.</p>
        ) : (
          <DataTable columns={columns} data={rows.data} isLoading={rows.isLoading} error={rows.error as Error | null} pagination={false}
            onRowClick={(r) => navigate(`/p/${pid}/apps/${r.id}`)} />
        )}
      </section>
      {offers.error && !offers.data && <LoadError subject="apps on offer" error={offers.error} retry={offers.refetch} />}
      {(hasVpn || ordinary.length > 0) && (
        <section aria-labelledby="apps-offered">
          <h2 id="apps-offered" className="mb-3 text-base font-semibold">Install an app</h2>
          <ul className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
            {hasVpn && <li>
              <Card className="h-full gap-4">
                <CardHeader><CardTitle><h3>VPN</h3></CardTitle><Badge variant="outline">Preview</Badge></CardHeader>
                <CardContent className="grid gap-3 text-sm">
                  <p className="text-muted-foreground">Reach selected project networks from outside this cloud.</p>
                  {VPN.map((name) => {
                    const offer = orderedVpn.find((o) => o.name === name)
                    return <div key={name}><p>{VPN_LABELS[name]}</p>{offer ? <WhyNot offer={offer} places={places} />
                      : <p className="text-muted-foreground">Not enabled by your operator.</p>}</div>
                  })}
                  {canManage && orderedVpn.some((o) => o.locations.some((l) => l.ready)) &&
                    <Button asChild size="sm" className="w-fit"><Link to={`/p/${pid}/apps/new/vpn`} aria-label="Install VPN">Install</Link></Button>}
                </CardContent>
              </Card>
            </li>}
            {ordinary.map((o) => (
              <li key={o.name}>
                <Card className="h-full gap-4">
                  <CardHeader className="grid-cols-[auto_minmax(0,1fr)] items-center">
                    <AppIcon icon={o.icon} />
                    <div className="grid gap-1.5">
                      <CardTitle><h3>{o.title}</h3></CardTitle>
                      <p className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">{o.version}{o.stability === "preview" && <Badge variant="outline">Preview</Badge>}</p>
                    </div>
                  </CardHeader>
                  <CardContent className="grid flex-1 content-between gap-4 text-sm">
                    <p className="text-muted-foreground">{o.summary}</p>
                    <div className="grid gap-3">
                      <WhyNot offer={o} places={places} />
                      {canManage && o.locations.some((l) => l.ready) && (
                        <Button asChild size="sm" className="w-fit"><Link to={`/p/${pid}/apps/new/${o.name}`} aria-label={`Install ${o.title}`}>Install</Link></Button>
                      )}
                    </div>
                  </CardContent>
                </Card>
              </li>
            ))}
          </ul>
          {canManage === false && <p className="mt-3 text-sm text-muted-foreground">To install an app you need the permission {MANAGE} in this project.</p>}
        </section>
      )}
    </>
  )
}
