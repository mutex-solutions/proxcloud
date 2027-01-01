import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"
import { grantedRepos, type BuildsGrant, type SourceChoice } from "@/lib/function-builds"
import { useBranches, type GitHubPurpose } from "./useFunctionBuilds"

// A branch of a connected repository: chosen from GitHub's list, or typed when there is no list.
export function BranchField({ id, pid, purpose, linkId, repositoryId, defaultBranch, value, onChange }: {
  id: string; pid: string; purpose?: GitHubPurpose; linkId?: string; repositoryId?: number; defaultBranch?: string; value: string; onChange: (branch: string) => void
}) {
  const branches = useBranches(pid, linkId, repositoryId, purpose)
  // A failed refresh keeps the old list in data: a new branch may be missing from it, so the name is typed then.
  const listed = branches.isError ? undefined : branches.data
  // A saved branch that is gone, or not listed, stays visible until another one is chosen.
  const names = listed && [...new Set([...(value ? [value] : []), ...listed])]
  return <>
    <Label htmlFor={id}>Branch</Label>
    {names?.length ? <Select value={value} onValueChange={branch => { if (branch) onChange(branch) }}>
      <SelectTrigger id={id}><SelectValue placeholder="Choose a branch" /></SelectTrigger>
      <SelectContent>{names.map(name => <SelectItem key={name} value={name}>{name}{name === defaultBranch && " (default)"}</SelectItem>)}</SelectContent>
    </Select> : <Input id={id} value={value} maxLength={255} disabled={!repositoryId || branches.isLoading} onChange={e => onChange(e.target.value)} placeholder="main" />}
    {branches.isLoading && <p role="status" className="text-xs text-muted-foreground">Loading branches…</p>}
    {listed && value && !listed.includes(value) && <p className="text-xs text-muted-foreground">GitHub does not list this branch now.</p>}
    {branches.isError && <div className="flex items-center justify-between gap-2">
      <p role="alert" className="text-xs text-destructive">{branches.error.message}. You can also enter the branch name.</p>
      <Button type="button" size="sm" variant="outline" onClick={() => void branches.refetch()}>Load branches again</Button>
    </div>}
  </>
}

export function BuildSourceFields({ pid, grant, value, change }: { pid: string; grant: BuildsGrant; value: SourceChoice; change: (s: SourceChoice) => void }) {
  const repos = grantedRepos(grant)
  const selected = repos.find(r => r.linkId === value.linkId && r.id === value.repositoryId)
  return <fieldset className="grid gap-2">
    <legend className="mb-2 text-sm font-medium">Build source</legend>
    <Label htmlFor="fn-source-repo">Connected repository</Label>
    <Select disabled={!repos.length} value={selected ? `${selected.linkId}:${selected.id}` : ""} onValueChange={key => {
      const r = repos.find(r => `${r.linkId}:${r.id}` === key)
      if (r) change({ ...value, linkId: r.linkId, repositoryId: r.id, branch: r.default_branch || "" })
    }}>
      <SelectTrigger id="fn-source-repo"><SelectValue placeholder="Choose a repository" /></SelectTrigger>
      <SelectContent>{repos.map(r => <SelectItem key={`${r.linkId}:${r.id}`} value={`${r.linkId}:${r.id}`}>{r.full_name} · installation {r.linkId}</SelectItem>)}</SelectContent>
    </Select>
    {!repos.length && <p className="text-xs text-muted-foreground">Connect a repository to this project first.</p>}
    <BranchField id="fn-source-branch" pid={pid} linkId={selected?.linkId} repositoryId={selected?.id}
      defaultBranch={selected?.default_branch} value={value.branch} onChange={branch => change({ ...value, branch })} />
    <Label htmlFor="fn-source-root">Build context directory</Label>
    <Input id="fn-source-root" value={value.rootDir} maxLength={512} onChange={e => change({ ...value, rootDir: e.target.value })} placeholder="Repository root (default)" />
    <Label htmlFor="fn-source-file">Dockerfile path</Label>
    <Input id="fn-source-file" value={value.dockerfile} maxLength={512} onChange={e => change({ ...value, dockerfile: e.target.value })} placeholder="Dockerfile" />
    <div className="flex items-center justify-between gap-3">
      <Label htmlFor="fn-source-auto">Build and deploy future branch changes</Label>
      <Switch id="fn-source-auto" checked={value.autoDeploy} onCheckedChange={autoDeploy => change({ ...value, autoDeploy })} />
    </div>
    <p className="text-xs text-muted-foreground">Saving requests the branch head once. With automatic builds on, whoever can push to this branch can change the code that runs with your function’s secrets.</p>
  </fieldset>
}
