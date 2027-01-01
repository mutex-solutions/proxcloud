import { useMutation } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { apiFetch } from "@/lib/api"
import { useGitHubGrant, type GitHubPurpose } from "./useFunctionBuilds"
export type { Installation } from "@/lib/function-builds"

export function GitHubConnect({ pid, purpose = "builds" }: { pid: string; purpose?: GitHubPurpose }) {
  const base = `/project/${encodeURIComponent(pid)}/github`
  const agents = purpose === "agents"
  const offered = useGitHubGrant(pid, purpose)
  const connect = useMutation({ mutationFn: (installed: boolean) => apiFetch<{ url: string }>(`${base}/connect`, { body: { purpose, installed } }),
    onSuccess: ({ url }) => { const u = new URL(url); if (u.origin === "https://github.com") window.location.assign(u.href) } })
  if (agents && offered.isError) return <p role="alert" className="text-sm text-destructive-text">The GitHub connection could not be read: {offered.error.message}</p>
  if (!offered.isSuccess || offered.data?.purpose !== purpose) return null
  const names = (offered.data.installations ?? []).flatMap(i => i.repositories ?? []).map(r => r.full_name).join(", ")
  return <section className="mb-5 space-y-2" aria-label={agents ? "GitHub repositories for coding tasks" : "GitHub builds connection"}>
    <h2 className="font-medium">GitHub repositories</h2>
    <p className="text-sm wrap-anywhere">{names || "No repositories connected."}</p>
    {agents && <p className="text-sm text-muted-foreground">Coding tasks may read these repositories. The portal opens a draft pull request in them only after you approved a change.</p>}
    {!agents && offered.data.buildsEnabled === false && <p className="text-sm text-muted-foreground">You can connect repositories, but function builds are not enabled for this project.</p>}
    <div className="flex flex-wrap gap-2"><Button variant="outline" disabled={connect.isPending} onClick={() => connect.mutate(false)}>Install GitHub App</Button>
      <Button variant="outline" disabled={connect.isPending} onClick={() => connect.mutate(true)}>{agents && names ? "Change repositories" : "Connect an existing installation"}</Button></div>
    {connect.isError && <p role="alert">Could not start the connection. You need manage access on this project.</p>}
  </section>
}
