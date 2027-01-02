// Container registry: the project's private images, what they take of its quota, and the tokens that push and pull them.
import { useContext, useId, useState } from "react"
import { useIsFetching, useMutation, useQueries, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { ChevronRight, Package, RefreshCw, Tags, Trash2, TriangleAlert } from "lucide-react"

import { EmptyState } from "@/components/empty-state"
import { PageHeader } from "@/components/layout/PageHeader"
import { LoadMore } from "@/components/load-more"
import { LoadError } from "@/components/load-error"
import { WhileMayManage } from "@/components/while-allowed"
import { Alert, AlertDescription } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Spinner } from "@/components/ui/spinner"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { ApiError, apiFetch, apiFetchEnvelope } from "@/lib/api"
import { fmtBytes, fmtDateTime, timeAgo } from "@/lib/format"
import { LocationContext, locationName, useLocations, useProjectId, useUIMenu } from "@/lib/hooks"
import type { Location, Registry, RegistryTag, RegistryTagDeleted } from "@/lib/types"
import { cn } from "@/lib/utils"
import { Snippet } from "@/pages/platform/SandboxApiKeys"
import { ImageReport } from "./ImageReport"
import { LifeCycle } from "./LifeCycle"
import { RegistryTokens } from "./RegistryTokens"
import { Mirrors } from "./Mirrors"
import { loginCommand, useManageRegistry, useRegistry, useRepositories, useTags, type RegistryTarget } from "./useRegistry"

function Loading({ subject }: { subject: string }) {
  return (
    <p role="status" className="flex items-center gap-2 text-sm text-muted-foreground">
      <Spinner aria-hidden="true" /> Loading {subject}…
    </p>
  )
}

function Usage({ registry }: { registry: Registry }) {
  const { usedBytes, measuredAt } = registry
  const quotaBytes = registry.quotaGiB * 1024 ** 3
  // The portal has no count: 0 is no figure then, and the API does not say why (docs/api.md names the reasons).
  if (!measuredAt) {
    return (
      <div className="space-y-2">
        <p>Not measured yet. The quota is {fmtBytes(quotaBytes)}.</p>
        <p className="text-muted-foreground">
          The portal has no count of what is stored. The first one comes about ten minutes after the first push: refresh this page
          then. If there is still none, ask your operator.
        </p>
      </div>
    )
  }
  const full = usedBytes >= quotaBytes
  const valueText = `${fmtBytes(usedBytes)} used of ${fmtBytes(quotaBytes)}`
  return (
    <div className="space-y-2">
      <p className="font-mono tabular-nums">{valueText}</p>
      {quotaBytes > 0 && (
        <div
          role="meter"
          aria-label="Project registry storage"
          aria-valuemin={0}
          aria-valuemax={quotaBytes}
          aria-valuenow={Math.min(usedBytes, quotaBytes)}
          aria-valuetext={valueText}
          className="h-2 bg-muted"
        >
          <div
            className={cn("h-full", full ? "bg-destructive" : "bg-primary")}
            style={{ width: `${Math.min(usedBytes / quotaBytes, 1) * 100}%` }}
          />
        </div>
      )}
      <p className={full ? "text-destructive-text" : "text-muted-foreground"}>
        {full
          ? "Quota reached: a push is refused until there is space. Delete images; the space of broken uploads comes back by itself within about an hour. The quota does not stop pulls."
          : `${fmtBytes(quotaBytes - usedBytes)} remaining`}
        {` · counted ${timeAgo(measuredAt)}`}
        {registry.usageStale ? " · measurement is stale" : ""}
      </p>
      {!!registry.templateBytes && <p className="text-muted-foreground">Sandbox templates: {fmtBytes(registry.templateBytes)}. {!!registry.retainedTemplateBytes && <>{fmtBytes(registry.retainedTemplateBytes)} retained after deletion (counts toward quota, not billed).</>}</p>}
    </div>
  )
}

// The portal writes these itself and refuses to delete them here: what builds push, and the tags that keep an image
// for a function's rollback.
const keptByPlatform = (repository: string, tag: string) => repository.startsWith("functions/") || tag.startsWith("proxcloud-")

function TagList({ pid, target, repository, onDelete }: { pid: string; target: RegistryTarget; repository: string; onDelete: (tag: RegistryTag) => void }) {
  const tags = useTags(pid, target, repository)
  const manage = useManageRegistry(pid)
  if (tags.error) return <LoadError subject="tags" error={tags.error} retry={() => void tags.refetch()} />
  if (!tags.data) return <Loading subject="tags" />
  if (!tags.data.length) return <EmptyState icon={Tags} title="No tags in this repository" />
  const pullsSince = tags.data[0].pullsSince
  return (
    <div className="space-y-3">
      {pullsSince && (
        <p className="text-sm text-muted-foreground">
          Pull history since {fmtDateTime(pullsSince)}. Earlier records may be incomplete. The portal checks for activity every five minutes.
          Refresh the registry to see updates. Pulls are recorded at most once an hour per manifest digest.
        </p>
      )}
      <ul aria-label="Tags" className="divide-y">
        {tags.data.map((tag) => {
          const kept = keptByPlatform(repository, tag.name) || !!tag.importHolds?.length
          const functions = tag.usedBy?.length ? `for function ${tag.usedBy.join(", ")}` : ""
          return (
            <li key={tag.name} className="py-3 first:pt-0 last:pb-0">
              <div className="flex items-start justify-between gap-3">
                <div className="min-w-0">
                  <h3 className="font-medium wrap-anywhere">{tag.name}</h3>
                  {!!tag.importHolds?.length && <p className="text-xs text-muted-foreground">Held by sandbox import {tag.importHolds.join(", ")}</p>}
                  {(kept || functions) && (
                    <p className="text-xs text-muted-foreground">{kept ? `Kept by the platform ${functions}` : `Needed ${functions}`}</p>
                  )}
                </div>
                {!kept && manage && (
                  <Button variant="ghost" size="sm" onClick={() => onDelete(tag)} aria-label={`Delete tag ${tag.name}`}>
                    <Trash2 aria-hidden="true" /> Delete
                  </Button>
                )}
              </div>
              <dl className={cn("mt-2 grid grid-cols-2 gap-3 text-sm sm:gap-6", pullsSince ? "lg:grid-cols-[1fr_auto_auto_auto]" : "sm:grid-cols-[1fr_auto_auto]")}>
                <div className={pullsSince ? "max-lg:col-span-2" : "max-sm:col-span-2"}>
                  <dt className="text-eyebrow">Digest</dt>
                  <dd><code className="text-xs wrap-anywhere select-all">{tag.digest || "—"}</code></dd>
                </div>
                <div>
                  <dt className="text-eyebrow">Size</dt>
                  <dd>{fmtBytes(tag.sizeBytes)}</dd>
                </div>
                {pullsSince ? (
                  <>
                    <div>
                      <dt className="text-eyebrow">{tag.firstSeen ? "First seen" : "Pushed"}</dt>
                      <dd>{tag.pushedAt ? fmtDateTime(tag.pushedAt) : "Not known yet"}</dd>
                    </div>
                    <div>
                      <dt className="text-eyebrow">Last pulled</dt>
                      <dd>{tag.lastPulledAt ? fmtDateTime(tag.lastPulledAt) : "Not known yet"}</dd>
                    </div>
                  </>
                ) : (
                  <div>
                    <dt className="text-eyebrow">Created</dt>
                    <dd>{fmtDateTime(tag.createdAt ?? undefined)}</dd>
                  </div>
                )}
              </dl>
              <ImageReport key={tag.digest} pid={pid} target={target} repository={repository} tag={tag.name} digest={tag.digest} />
            </li>
          )
        })}
      </ul>
    </div>
  )
}

// The tag is gone in every case; what became of the image differs.
function deletedToast({ imageDeleted, cleanupPending }: RegistryTagDeleted) {
  if (cleanupPending) {
    toast.warning(imageDeleted ? "Tag and image deleted, one inside it is not yet" : "Tag deleted, its image is not yet", {
      // Only the job scheduler's jobs try again, and the page cannot tell whether they run.
      description: `The registry failed on the way. The portal tries again within minutes where your operator runs its scheduled jobs. In any case the registry removes an image without a tag once its push is more than 7 days ago. Until then the image${
        imageDeleted ? " that was inside" : ""} can still be pulled by its digest and takes space.`,
      duration: 30_000,
    })
  } else if (imageDeleted) {
    toast.success("Tag and image deleted")
  } else {
    toast.success("Tag deleted", { description: "The image stays: another tag, another image or a function needs it." })
  }
}

function DeleteTagDialog({ pid, target, repository, tag, onClose }: { pid: string; target: RegistryTarget; repository: string; tag: RegistryTag; onClose: () => void }) {
  const qc = useQueryClient()
  const remove = useMutation({
    mutationFn: () =>
      apiFetch<RegistryTagDeleted>(`/project/${pid}/registry/tags?repository=${encodeURIComponent(repository)}&tag=${encodeURIComponent(tag.name)}${target.search.replace("?", "&")}`, { method: "DELETE", cloud: target.cloud }),
    onSuccess: (result) => {
      deletedToast(result)
      void qc.invalidateQueries({ queryKey: ["registry", pid] })
      onClose()
    },
  })
  return (
    // Stays open while the request runs: its success would close the dialog of the next tag.
    <Dialog open onOpenChange={(o) => !o && !remove.isPending && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Delete tag?</DialogTitle>
          <DialogDescription className="wrap-anywhere">
            {`"${repository}:${tag.name}" is deleted. When no other tag or image needs the image, it is deleted too and cannot be pulled again.`}
          </DialogDescription>
        </DialogHeader>
        <ul className="list-disc space-y-1 pl-5 text-sm text-muted-foreground">
          <li>The portal does not know which clusters or servers use the image. Check them first.</li>
          <li>Only space that no other tag or image uses comes back, within about an hour. Shared layers stay.</li>
          <li>
            The images inside a multi-platform image are deleted with it, also for pulls by digest, unless they have a tag of
            their own or belong to another image.
          </li>
          <li>A push to this repository at the same moment may have to be repeated.</li>
        </ul>
        {remove.error && (
          <Alert variant="destructive">
            <TriangleAlert aria-hidden="true" />
            <AlertDescription>{remove.error.message}</AlertDescription>
          </Alert>
        )}
        <DialogFooter>
          <Button variant="outline" disabled={remove.isPending} onClick={onClose}>Cancel</Button>
          <Button variant="destructive" disabled={remove.isPending} onClick={() => remove.mutate()}>
            {remove.isPending ? "Deleting…" : "Delete tag"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

// A REGISTRY row measures bytes, not repositories. Read the other registries only for an empty list.
function EmptyRepositories({ pid }: { pid: string }) {
  const selection = useContext(LocationContext)
  const providers = useQueryClient().getQueryData<Location[]>(["locations", pid]) ?? []
  const others = selection?.choices.filter((p) => p.location !== selection.current.location) ?? []
  const totals = useQueries({ queries: others.map(({ location, counts }) => {
    const ids = [...new Set(providers.filter((p) => p.location === location && p.resourceTypes?.includes("REGISTRY")).map((p) => p.serviceId))]
    if (!ids.length && counts?.REGISTRY) ids.push(undefined) // retained registry, no new offering
    return {
      queryKey: ["registry", pid, "repository-count", ids, location],
      queryFn: async () => {
        const path = `/project/${pid}/registry/repositories?location=${encodeURIComponent(location)}&limit=1`
        const pages = await Promise.all(ids.map((id) => apiFetchEnvelope<string[]>(path, id ? { headers: { "x-service-id": id } } : {})))
        return pages.reduce((n, page) => n + (page.paging?.total ?? page.data?.length ?? 0), 0)
      },
    }
  }) })
  return <EmptyState icon={Package} title={`No repositories yet${selection ? ` in ${locationName(selection.current)}` : ""}`}
    hint="A repository appears here after its first image is pushed."
    action={selection && others.map((p, i) => totals[i].data ? (
      <Button key={p.location} variant="link" size="sm" onClick={() => selection.select(p.location)}>
        {totals[i].data} in {locationName(p)}
      </Button>
    ) : null)} />
}

function Repositories({ pid, target }: { pid: string; target: RegistryTarget }) {
  const id = useId()
  const list = useRepositories(pid, target)
  const [selected, setSelected] = useState<string | null>(null)
  const [toDelete, setToDelete] = useState<{ repository: string; tag: RegistryTag } | null>(null)
  // Rows that are there stay when the next page or a refresh fails.
  const retry = () => void (list.isFetchNextPageError ? list.fetchNextPage() : list.refetch())
  const error = list.error && <LoadError subject="repositories" error={list.error} retry={retry} />
  if (list.isPending) return <Loading subject="repositories" />
  if (!list.rows.length) {
    return error || <EmptyRepositories pid={pid} />
  }
  return (
    <div className="space-y-3">
      {error}
      <ul aria-label="Repositories" className="divide-y border bg-card">
        {list.rows.map((name, index) => {
          const expanded = selected === name
          const panelId = `${id}-tags-${index}`
          return (
            <li key={name}>
              <Button
                type="button"
                variant="ghost"
                className="h-auto w-full justify-start py-3 text-left font-sans text-sm tracking-normal whitespace-normal normal-case"
                aria-expanded={expanded}
                aria-controls={panelId}
                onClick={() => setSelected(expanded ? null : name)}
              >
                <ChevronRight className={expanded ? "rotate-90" : undefined} aria-hidden="true" />
                <span className="wrap-anywhere">{name}</span>
              </Button>
              <div id={panelId} hidden={!expanded} className="border-t bg-background p-4">
                {expanded && <TagList pid={pid} target={target} repository={name} onDelete={(tag) => setToDelete({ repository: name, tag })} />}
              </div>
            </li>
          )
        })}
      </ul>
      <LoadMore
        hasNextPage={list.hasNextPage}
        isFetching={list.isFetchingNextPage}
        onClick={() => void list.fetchNextPage()}
        count={list.rows.length}
        noun="repo"
      />
      {toDelete && <WhileMayManage pid={pid}><DeleteTagDialog pid={pid} target={target} {...toDelete} onClose={() => setToDelete(null)} /></WhileMayManage>}
    </div>
  )
}

export default function RegistryPage() {
  const pid = useProjectId()
  const qc = useQueryClient()
  const menu = useUIMenu(pid).data?.menu
  const at = useContext(LocationContext)?.current.location
  const locations = useLocations(pid, { retryOnMount: false }).data
  const offered = locations?.some((p) => p.resourceTypes?.includes("REGISTRY"))
  // A retained token alone is not an image offering or a storage row.
  const stored = locations?.length ? locations.some((p) => (!at || p.location === at) && p.counts?.REGISTRY)
    : qc.getQueryData<Record<string, number>>(["locations", pid, "counts"])?.REGISTRY
  const tokensOnly = menu?.retainedRegistryTokens && !offered && !stored
  const registry = useRegistry(pid, !tokensOnly)
  const canCreate = at ? !!registry.target.cloud : !!offered || (!menu?.retainedRegistryTokens && !!menu?.items?.registry?.enabled)
  const fetching = useIsFetching({ queryKey: ["registry", pid] }) > 0
  // A new project is attached by the call the shell makes on entry, which may take minutes: until it is done a 404 says
  // nothing about the operator.
  const attaching = useIsFetching({ queryKey: ["project-init", pid] }) > 0
  const refresh = () => void qc.invalidateQueries({ queryKey: ["registry", pid] })
  const info = registry.data
  const missing = !info && registry.error instanceof ApiError && registry.error.status === 404
  if (tokensOnly || (menu?.retainedRegistryTokens && missing)) {
    return (
      <div className="min-w-0">
        <PageHeader title="Access tokens" eyebrow="Container registry" />
        <RegistryTokens key={pid} pid={pid} target={registry.target} canCreate={false} />
      </div>
    )
  }
  // The menu is the site's: it has the entry also for a project that is not attached to the registry.
  if (missing) {
    if (attaching) return <Loading subject="container registry" />
    return (
      <EmptyState
        resourceType="REGISTRY"
        title="Container registry is not available in this project"
        hint="It is not set up for this project. If it should be, ask your operator."
        action={<Button variant="outline" onClick={refresh}>Check again</Button>}
      />
    )
  }
  return (
    <div className="min-w-0">
      <PageHeader
        title="Container registry"
        eyebrow="Platform"
        description="Private container images of this project."
        actions={
          <>
            {registry.picker}
            <Button variant="outline" size="sm" onClick={refresh} disabled={fetching} aria-label="Refresh registry">
              <RefreshCw className={fetching ? "size-4 animate-spin" : "size-4"} />
            </Button>
          </>
        }
      />
      {info?.state === "UNAVAILABLE" && (
        <Alert variant="destructive" className="mb-6">
          <TriangleAlert aria-hidden="true" />
          <AlertDescription>
            The registry does not answer at the moment. Pushes and pulls fail until it is back; containers that run go on.
          </AlertDescription>
        </Alert>
      )}
      <section className="mb-6 space-y-3 border bg-card p-4 text-sm">
        <h2 className="font-semibold">Project storage</h2>
        {info ? <Usage registry={info} />
          : registry.error ? <LoadError subject="storage usage" error={registry.error} retry={() => void registry.refetch()} />
          : <Loading subject="storage usage" />}
      </section>
      {/* Keyed by project: an open dialog, with a new token in it, must not stay for the next one. */}
      <Tabs key={`${pid}:${registry.target.cloud?.serviceId}`} defaultValue="images">
        <TabsList className="max-w-full flex-wrap">
          <TabsTrigger value="images">Images</TabsTrigger>
          {info?.mirrors && <TabsTrigger value="mirrors">Mirrors</TabsTrigger>}
          <TabsTrigger value="lifecycle">Life cycle</TabsTrigger>
          <TabsTrigger value="tokens">Access tokens</TabsTrigger>
        </TabsList>
        <TabsContent value="images" className="grid min-w-0 grid-cols-1 gap-4">
          <h2 className="sr-only">Repositories</h2>
          <Repositories pid={pid} target={registry.target} />
          {info && (
            <details className="min-w-0 border p-4">
              <summary className="cursor-pointer text-sm font-medium">Push an image</summary>
              <div className="mt-3 grid grid-cols-1 gap-3">
                <p className="text-sm text-muted-foreground">
                  Create an access token that may push. The login asks for a password: paste the token.
                </p>
                {/* Apart from the push: pasted together, the login would read the next command as the password. */}
                <Snippet label="login command" text={loginCommand(info.host)} />
                <Snippet
                  label="push commands"
                  text={`docker tag my-app:1.0 ${info.host}/${info.prefix}/my-app:1.0\ndocker push ${info.host}/${info.prefix}/my-app:1.0`}
                />
              </div>
            </details>
          )}
          <p className="text-xs text-muted-foreground">
            An image without a tag and pushed more than 7 days ago is deleted, unless it is part of a multi-platform image
            that stays. The registry has no copy outside its host: do not keep the only copy of an image here.
          </p>
        </TabsContent>
        {info?.mirrors && <TabsContent value="mirrors" className="min-w-0">
          <Mirrors pid={pid} target={registry.target} prefix={`${info.host}/${info.prefix}`} />
        </TabsContent>}
        <TabsContent value="lifecycle" className="min-w-0">
          <LifeCycle pid={pid} target={registry.target} />
        </TabsContent>
        <TabsContent value="tokens" className="min-w-0">
          <RegistryTokens pid={pid} target={registry.target} canCreate={canCreate} />
        </TabsContent>
      </Tabs>
    </div>
  )
}
