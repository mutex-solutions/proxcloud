import { Link, useParams } from "react-router-dom"
import { Cloud, Copy } from "lucide-react"
import { toast } from "sonner"
import { PageHeader } from "@/components/layout/PageHeader"
import { EmptyState } from "@/components/empty-state"
import { StatusBadge } from "@/components/status-badge"
import {
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbLink,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
} from "@/components/ui/breadcrumb"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Skeleton } from "@/components/ui/skeleton"
import { useAdminGet } from "@/lib/hooks"
import { fmtDateTime } from "@/lib/format"
import { NetworkSpeedCard } from "./NetworkSpeedCard"
import {
  projectOf, resourceCreatedAt, resourceDiskUse, resourceMessage, resourceName, resourceStatus, resourceStored, useResourceCluster, type CloudResourceRow,
} from "./resourceFields"

// GET /admin/cloud-resource/{id} — the typed CloudResource doc, or {} when absent (httpx.Empty).
export default function CloudResourceDetailPage() {
  const { id = "" } = useParams()
  const path = `/admin/cloud-resource/${id}`
  const { data: res, isLoading, isError, error, dataUpdatedAt } = useAdminGet<CloudResourceRow>(path)
  const clusterOf = useResourceCluster(res ? [res] : [], dataUpdatedAt)
  const crumbs = (
    <Breadcrumb>
      <BreadcrumbList>
        <BreadcrumbItem>
          <BreadcrumbLink asChild>
            <Link to="/clients/cloud-resources">Cloud resources</Link>
          </BreadcrumbLink>
        </BreadcrumbItem>
        <BreadcrumbSeparator />
        <BreadcrumbItem>
          <BreadcrumbPage className="font-mono text-xs">{id}</BreadcrumbPage>
        </BreadcrumbItem>
      </BreadcrumbList>
    </Breadcrumb>
  )

  if (isLoading) {
    return (
      <>
        <PageHeader title="Cloud resource" eyebrow="Clients" breadcrumb={crumbs} description="Loading…" />
        <Skeleton className="h-64" />
      </>
    )
  }
  if (isError) {
    return (
      <>
        <PageHeader title="Cloud resource" eyebrow="Clients" breadcrumb={crumbs} description="Failed to load." />
        <div className="border bg-muted/40 p-4 text-sm text-muted-foreground">{(error as Error).message}</div>
      </>
    )
  }
  // Absent resource → the API returns an empty {} envelope.
  if (!res?.id) {
    return (
      <>
        <PageHeader
          title="Cloud resource"
          eyebrow="Clients"
          breadcrumb={crumbs}
          description="This resource does not exist."
        />
        <EmptyState
          icon={Cloud}
          title="Resource not found"
          hint="It may have been deleted or archived."
          action={
            <Button variant="outline" asChild>
              <Link to="/clients/cloud-resources">Back to cloud resources</Link>
            </Button>
          }
        />
      </>
    )
  }

  const projectId = projectOf(res)
  const name = resourceName(res)
  const status = resourceStatus(res)
  const cluster = clusterOf(res)
  const type = (res.type as string | undefined)?.toLowerCase().replace(/_/g, " ") ?? "resource"

  return (
    <>
      <PageHeader
        title={name}
        eyebrow="Clients"
        breadcrumb={crumbs}
        description={`Cloud ${type} — cached copy of the live cloud object.`}
        actions={projectId && (
          <Button variant="outline" size="sm" asChild>
            <Link to={`/clients/projects/${projectId}`}>Open project to sync</Link>
          </Button>
        )}
      />

      <div className="grid gap-4">
        {cluster && (
          <p className="border bg-muted/40 p-3 text-sm">
            Machine of Kubernetes cluster{" "}
            {cluster.id ? <Link className="underline underline-offset-4" to={`/clients/cloud-resources/${cluster.id}`}>{cluster.name}</Link> : cluster.name}
            . To renew it, replace it under <strong>Machines</strong> on the{" "}
            {cluster.serviceId ? <Link className="underline underline-offset-4" to={`/system/cloud-providers/${cluster.serviceId}`}>provider's page</Link> : "provider's page"}
            . To remove it, the project lowers the count of its node group.
          </p>
        )}
        {resourceMessage(res) && (
          <div className="border border-warning/40 bg-warning/10 p-3 text-sm" role="status">{resourceMessage(res)}</div>
        )}
        <Card>
          <CardHeader>
            <CardTitle className="text-base">Details</CardTitle>
          </CardHeader>
          <CardContent>
            <dl className="grid gap-x-8 gap-y-3 text-sm sm:grid-cols-2 lg:grid-cols-3">
              {/* What is stored in the container registry has a size and no status. */}
              <div>
                <dt className="text-eyebrow mb-1">{resourceStored(res) ? "Stored" : "Status"}</dt>
                <dd>{resourceStored(res) ?? <StatusBadge status={status} />}</dd>
              </div>
              {resourceDiskUse(res) && (
                <div>
                  <dt className="text-eyebrow mb-1">Disk in use</dt>
                  <dd>{resourceDiskUse(res)}</dd>
                </div>
              )}
              <div>
                <dt className="text-eyebrow mb-1">Type</dt>
                <dd className="capitalize">{type}</dd>
              </div>
              <div>
                <dt className="text-eyebrow mb-1">External ID</dt>
                <dd className="break-all font-mono text-xs">{res.externalId ?? "—"}</dd>
              </div>
              <div>
                <dt className="text-eyebrow mb-1">Project</dt>
                <dd>
                  {projectId ? (
                    <Link className="break-all font-mono text-xs hover:underline" to={`/clients/projects/${projectId}`}>
                      {projectId}
                    </Link>
                  ) : (
                    "—"
                  )}
                </dd>
              </div>
              <div>
                <dt className="text-eyebrow mb-1">Service</dt>
                <dd className="break-all font-mono text-xs">{res.serviceId ?? "—"}</dd>
              </div>
              <div>
                <dt className="text-eyebrow mb-1">Region</dt>
                <dd>{res.region ?? "—"}</dd>
              </div>
              <div>
                <dt className="text-eyebrow mb-1">Created</dt>
                <dd>{fmtDateTime(resourceCreatedAt(res))}</dd>
              </div>
              <div>
                <dt className="text-eyebrow mb-1">Updated</dt>
                <dd>{fmtDateTime(res.updatedAt)}</dd>
              </div>
            </dl>
          </CardContent>
        </Card>

        <NetworkSpeedCard key={id} row={res} path={path} />

        <Card>
          <CardHeader className="flex flex-row items-center justify-between">
            <CardTitle className="text-base">Raw data</CardTitle>
            {res.data && Object.keys(res.data).length ? (
              <Button
                variant="outline"
                size="sm"
                onClick={() => {
                  void navigator.clipboard?.writeText(JSON.stringify(res.data, null, 2))
                  toast.success("Raw JSON copied")
                }}
              >
                <Copy className="size-4" /> Copy JSON
              </Button>
            ) : null}
          </CardHeader>
          <CardContent>
            {res.data && Object.keys(res.data).length ? (
              <pre className="max-h-[32rem] overflow-auto bg-muted/40 p-4 font-mono text-xs leading-relaxed">
                {JSON.stringify(res.data, null, 2)}
              </pre>
            ) : (
              <p className="text-sm text-muted-foreground">No cached data for this resource.</p>
            )}
          </CardContent>
        </Card>
      </div>
    </>
  )
}
