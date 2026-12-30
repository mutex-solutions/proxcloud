import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Switch } from "@/components/ui/switch"
import { grantedRepos, type BuildsGrant, type SourceChoice } from "@/lib/function-builds"

export function BuildSourceFields({ grant, value, change }: { grant: BuildsGrant; value: SourceChoice; change: (s: SourceChoice) => void }) {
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
    <Label htmlFor="fn-source-branch">Branch</Label>
    <Input id="fn-source-branch" value={value.branch} maxLength={255} onChange={e => change({ ...value, branch: e.target.value })} placeholder="main" />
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
