import { useState } from "react"
import { useQuery } from "@tanstack/react-query"

import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { apiFetch } from "@/lib/api"
import { fmtDateTime } from "@/lib/format"
import type { RegistryTarget } from "./useRegistry"

const severities = ["Critical", "High", "Medium", "Low", "Unknown"] as const
type Counts = Record<Lowercase<(typeof severities)[number]>, number>
type Report = { repository: string; digest: string } & (
  { status: "MISSING" } | { status: "CURRENT" | "STALE"; counts: Counts; reportedAt: string }
)

export function ImageReport({ pid, target, repository, tag, digest }: {
  pid: string; target: RegistryTarget; repository: string; tag: string; digest: string
}) {
  const [open, setOpen] = useState(false)
  const supported = /^(?:sha256:[0-9a-f]{64}|sha512:[0-9a-f]{128})$/.test(digest)
  const report = useQuery({
    queryKey: ["registry", pid, "image-report", repository, digest, ...target.key],
    queryFn: async () => {
      const q = new URLSearchParams(target.search)
      q.set("repository", repository)
      q.set("digest", digest)
      const result = await apiFetch<Report>(`/project/${pid}/registry/image-report?${q}`, { cloud: target.cloud })
      if (result?.repository !== repository || result.digest !== digest) throw new Error("Unexpected image report")
      return result
    },
    enabled: open && supported,
    retry: false,
  })
  if (!supported) return null
  const data = report.data
  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <Button type="button" size="sm" variant="outline" className="mt-2 block" aria-label={`View image report for ${tag}`} onClick={() => setOpen(true)}>
        View image report
      </Button>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Image vulnerability report</DialogTitle>
          <DialogDescription className="wrap-anywhere">{repository}@{digest}</DialogDescription>
        </DialogHeader>
        {report.isFetching ? <p role="status">Loading image report…</p>
          : report.isError ? (
            <div className="space-y-2">
              <p role="alert">The image report could not be loaded.</p>
              <Button type="button" size="sm" variant="outline" onClick={() => void report.refetch()}>Retry</Button>
            </div>
          ) : data?.status === "MISSING" ? (
            <p role="status">No registry report is available for this digest. This does not mean there are no findings.</p>
          ) : data && (
            <div className="space-y-3 text-sm">
              {data.status === "STALE" && <p role="status">Stale report: these counts may no longer reflect current findings.</p>}
              <p>Reported by the registry on {fmtDateTime(data.reportedAt)}.</p>
              <dl className="grid grid-cols-2 gap-2">
                {severities.map((severity) => (
                  <div key={severity} className="flex justify-between gap-2">
                    <dt>{severity}</dt>
                    <dd className="tabular-nums">{data.counts[severity.toLowerCase() as Lowercase<typeof severity>]}</dd>
                  </div>
                ))}
              </dl>
            </div>
          )}
      </DialogContent>
    </Dialog>
  )
}
