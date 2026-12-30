import { useMutation, useQuery } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { apiFetch } from "@/lib/api"

export type Installation = { id: number; account: string; repositories: { id: number; full_name: string }[] | null }
export function GitHubConnect({ pid }: { pid: string }) {
  const base = `/project/${encodeURIComponent(pid)}/github`
  const offered = useQuery({ queryKey: ["github-builds", pid], enabled: !!pid, retry: false,
    queryFn: () => apiFetch<{ purpose: string; installations: Installation[] }>(`${base}?purpose=builds`) })
  const connect = useMutation({ mutationFn: (installed: boolean) => apiFetch<{ url: string }>(`${base}/connect`, { body: { purpose: "builds", installed } }),
    onSuccess: ({ url }) => { const u = new URL(url); if (u.origin === "https://github.com") window.location.assign(u.href) } })
  if (offered.data?.purpose !== "builds") return null
  return <section className="mb-5 space-y-2" aria-label="GitHub builds connection">
    <h2 className="font-medium">GitHub repositories</h2>
    <p className="text-sm">{offered.data.installations.flatMap(i => i.repositories ?? []).map(r => r.full_name).join(", ") || "No repositories connected."}</p>
    <div className="flex gap-2"><Button variant="outline" disabled={connect.isPending} onClick={() => connect.mutate(false)}>Install GitHub App</Button>
      <Button variant="outline" disabled={connect.isPending} onClick={() => connect.mutate(true)}>Connect an existing installation</Button></div>
    {connect.isError && <p role="alert">Could not start the connection. You need manage access on this project.</p>}
  </section>
}
