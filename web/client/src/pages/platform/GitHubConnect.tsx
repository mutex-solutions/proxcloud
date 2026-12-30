import { useMutation, useQuery } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { apiFetch } from "@/lib/api"
import type { BuildsGrant } from "@/lib/function-builds"
export type { Installation } from "@/lib/function-builds"

export function useBuildsGrant(pid: string) {
  return useQuery({ queryKey: ["github-builds", pid], enabled: !!pid, retry: false,
    queryFn: () => apiFetch<BuildsGrant>(`/project/${encodeURIComponent(pid)}/github?purpose=builds`) })
}
export function GitHubConnect({ pid }: { pid: string }) {
  const base = `/project/${encodeURIComponent(pid)}/github`
  const offered = useBuildsGrant(pid)
  const connect = useMutation({ mutationFn: (installed: boolean) => apiFetch<{ url: string }>(`${base}/connect`, { body: { purpose: "builds", installed } }),
    onSuccess: ({ url }) => { const u = new URL(url); if (u.origin === "https://github.com") window.location.assign(u.href) } })
  if (!offered.isSuccess || offered.data?.purpose !== "builds") return null
  return <section className="mb-5 space-y-2" aria-label="GitHub builds connection">
    <h2 className="font-medium">GitHub repositories</h2>
    <p className="text-sm">{(offered.data.installations ?? []).flatMap(i => i.repositories ?? []).map(r => r.full_name).join(", ") || "No repositories connected."}</p>
    {offered.data.buildsEnabled === false && <p className="text-sm text-muted-foreground">You can connect repositories, but function builds are not enabled for this project.</p>}
    <div className="flex gap-2"><Button variant="outline" disabled={connect.isPending} onClick={() => connect.mutate(false)}>Install GitHub App</Button>
      <Button variant="outline" disabled={connect.isPending} onClick={() => connect.mutate(true)}>Connect an existing installation</Button></div>
    {connect.isError && <p role="alert">Could not start the connection. You need manage access on this project.</p>}
  </section>
}
