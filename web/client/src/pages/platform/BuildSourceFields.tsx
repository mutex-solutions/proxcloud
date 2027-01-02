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
      <SelectTrigger id={id} className="w-full"><SelectValue placeholder="Choose a branch" /></SelectTrigger>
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

export function BuildSourceFields({ pid, grant, value, change, buildpacksOffered }: {
  pid: string; grant: BuildsGrant; value: SourceChoice; change: (s: SourceChoice) => void; buildpacksOffered: boolean
}) {
  const buildpacks = value.buildMethod === "buildpacks"
  const repos = grantedRepos(grant)
  const selected = repos.find(r => r.linkId === value.linkId && r.id === value.repositoryId)
  return <fieldset className="grid min-w-0 grid-cols-1 gap-2">
    <legend className="mb-2 text-sm font-medium">Build source</legend>
    <Label htmlFor="fn-source-repo">Connected repository</Label>
    <Select disabled={!repos.length} value={selected ? `${selected.linkId}:${selected.id}` : ""} onValueChange={key => {
      const r = repos.find(r => `${r.linkId}:${r.id}` === key)
      if (r) change({ ...value, linkId: r.linkId, repositoryId: r.id, branch: r.default_branch || "" })
    }}>
      <SelectTrigger id="fn-source-repo" className="w-full"><SelectValue placeholder="Choose a repository" /></SelectTrigger>
      <SelectContent>{repos.map(r => <SelectItem key={`${r.linkId}:${r.id}`} value={`${r.linkId}:${r.id}`}>{r.full_name} · installation {r.linkId}</SelectItem>)}</SelectContent>
    </Select>
    {!repos.length && <p className="text-xs text-muted-foreground">Connect a repository to this project first.</p>}
    <BranchField id="fn-source-branch" pid={pid} linkId={selected?.linkId} repositoryId={selected?.id}
      defaultBranch={selected?.default_branch} value={value.branch} onChange={branch => change({ ...value, branch })} />
    <Label htmlFor="fn-source-root">Build context directory</Label>
    <Input id="fn-source-root" value={value.rootDir} maxLength={512} onChange={e => change({ ...value, rootDir: e.target.value })} placeholder="Repository root (default)" />
    {(buildpacksOffered || buildpacks) && <>
      <Label htmlFor="fn-source-method">Build method</Label>
      <select id="fn-source-method" className="h-9 rounded-md border bg-background px-2 text-sm" value={buildpacks ? "buildpacks" : "dockerfile"}
        aria-describedby={buildpacks ? "fn-source-method-hint" : undefined}
        onChange={e => change({ ...value, buildMethod: e.target.value === "buildpacks" ? "buildpacks" : undefined })}>
        <option value="dockerfile">Dockerfile</option>
        <option value="buildpacks" disabled={!buildpacksOffered}>Buildpacks (no Dockerfile)</option>
      </select>
    </>}
    {buildpacks ? <div id="fn-source-method-hint" className="grid gap-1 text-xs">
      {!buildpacksOffered && <p role="alert" className="text-destructive">Buildpacks are not available at this location. Choose Dockerfile to continue here.</p>}
      <p className="text-muted-foreground">Leave command and args empty so the image launcher starts the app. Listen on <code>0.0.0.0:$PORT</code>. For Java, start with at least 1024 MiB of runtime memory, not the 256 MiB default.</p>
    </div> : <>
      <Label htmlFor="fn-source-file">Dockerfile path</Label>
      <Input id="fn-source-file" value={value.dockerfile} maxLength={512} onChange={e => change({ ...value, dockerfile: e.target.value })} placeholder="Dockerfile" />
    </>}
    <div className="flex items-center justify-between gap-3">
      <Label htmlFor="fn-source-auto">Build and deploy future branch changes</Label>
      <Switch id="fn-source-auto" checked={value.autoDeploy} onCheckedChange={autoDeploy => change({ ...value, autoDeploy })} />
    </div>
    <p className="text-xs text-muted-foreground">Saving requests the branch head once. With automatic builds on, whoever can push to this branch can change the code that runs with your function’s secrets.</p>
  </fieldset>
}
