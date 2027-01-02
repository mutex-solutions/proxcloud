import { useState } from "react"
import { useMutation, useQuery } from "@tanstack/react-query"
import { toast } from "sonner"
import { StatusBadge } from "@/components/status-badge"
import { Button } from "@/components/ui/button"
import { apiFetch } from "@/lib/api"
import { timeAgo } from "@/lib/format"
import { buildMethodLabel, emptySource, hasRepo, sourceBody, type BuildLogs, type BuildsGrant, type SourceChoice } from "@/lib/function-builds"
import type { CloudFunction } from "@/lib/types"
import { BuildSourceFields } from "./BuildSourceFields"
import { functionPath, requestBuildChange, type useBuildHistory } from "./useFunctionBuilds"

export function AttemptLogs({ pid, fn, build }: { pid: string; fn: string; build: string }) {
  const logs = useQuery({ queryKey: ["function-build-log", pid, fn, build], retry: false, gcTime: 0,
    queryFn: () => apiFetch<BuildLogs>(`${functionPath(pid, fn)}/builds/${encodeURIComponent(build)}/log`) })
  return <section aria-label="Archived build logs" className="grid gap-2">
    <div className="flex items-center justify-between gap-2"><h4 className="text-sm font-medium">Archived attempt logs</h4>
      <Button size="sm" variant="outline" disabled={logs.isFetching} onClick={() => void logs.refetch()}>Refresh logs</Button></div>
    {logs.isError ? <p role="alert">{logs.error.message}</p> : logs.isPending ? <p>Loading logs…</p> : !logs.data.attempts.length ? <p>No attempts recorded yet.</p> :
      logs.data.attempts.map((attempt, i) => <div key={i} className="grid gap-1 text-sm">
        <h5 className="font-medium">Attempt {i + 1}</h5>
        {!attempt.archived && <p>Logs have not been archived yet.</p>}
        {attempt.lost && <p>Some or all stage logs were lost.</p>}
        {attempt.archived && !attempt.lost && !attempt.stages?.length && <p>No stage output.</p>}
        {attempt.stages?.map(stage => <div key={stage.phase}>
          <p className="text-xs font-medium">{stage.phase}{stage.truncated && " · truncated"}</p>
          <pre tabIndex={0} className="max-h-56 overflow-auto whitespace-pre-wrap break-all bg-muted p-2 text-xs">{stage.text || "No log lines."}</pre>
        </div>)}
      </div>)}
  </section>
}

function SourceActions({ pid, fn, grant, buildpacksOffered, refresh }: {
  pid: string; fn: CloudFunction; grant?: BuildsGrant; buildpacksOffered: boolean; refresh: () => void
}) {
  const [draft, setDraft] = useState<SourceChoice>(fn.source ?? emptySource)
  const [editing, setEditing] = useState(false)
  const saved = fn.source
  const launcherOverride = draft.buildMethod === "buildpacks" && !!(fn.command?.length || fn.args?.length)
  const body = launcherOverride ? undefined : sourceBody(grant, draft, buildpacksOffered)
  const offered = !!saved && hasRepo(grant, saved) && grant?.buildsEnabled !== false
  const methodOff = saved?.buildMethod === "buildpacks" && !buildpacksOffered
  const action = useMutation({ mutationFn: (op: "manual" | "save" | "disconnect" | "endFollow") => requestBuildChange(pid, fn.id, op, body), onSuccess: (_r, op) => {
    toast.success(op === "disconnect" ? "Source disconnected" : op === "endFollow" ? "Tag no longer followed" : "Build requested")
    setEditing(false)
    refresh()
  }, onError: (e: Error) => {
    toast.error(e.message) // the dialog or the tab that shows it may be closed by now
    refresh()
  } })
  const busy = action.isPending || fn.status === "DEPLOYING"
  return <section aria-label="Function build source" className="grid gap-2 border p-3 text-sm">
    <h3 className="font-medium">Source settings</h3>
    {saved ? <>
      <p className="break-all">{saved.repository} · {saved.branch}</p>
      <p className="text-xs text-muted-foreground">{saved.paused ? "Paused" : saved.autoDeploy ? "Watching branch changes" : "Manual builds"} · Context: {saved.rootDir || "repository root"} · {saved.buildMethod ? buildMethodLabel(saved) : `Dockerfile: ${saved.dockerfile}`}</p>
      {saved.sourceError && <p role="status">{saved.sourceError}</p>}
      {!offered && <p>{grant && !hasRepo(grant, saved) ? "This repository is no longer in the project’s grant. Reconnect it or choose another." : "GitHub Builds is not available for this project now."}</p>}
      {methodOff && !editing && <p>Buildpacks are not available at this location.</p>}
      {fn.suspended && <p>Resume the function before requesting a build.</p>}
      {!editing && <div className="flex flex-wrap gap-2">
        <Button size="sm" disabled={!offered || methodOff || fn.suspended || busy} onClick={() => action.mutate("manual")}>{saved.paused ? "Resume and build latest" : "Build latest commit"}</Button>
        <Button size="sm" variant="outline" disabled={busy || !grant} onClick={() => setEditing(true)}>Edit source</Button>
        {fn.image && <Button size="sm" variant="outline" disabled={busy} onClick={() => action.mutate("disconnect")}>Disconnect source</Button>}
      </div>}
      {!editing && <p className="text-xs text-muted-foreground">Requesting the latest commit supersedes older pending builds{saved.autoDeploy && saved.paused ? " and resumes automatic builds" : ""}. Disconnecting stops future builds; it does not roll back the serving image.</p>}
    </> : fn.imageFollow ? <><p>End tag following before attaching a repository. Pausing a followed tag keeps its configuration.</p>
      <Button size="sm" variant="outline" disabled={busy} onClick={() => action.mutate("endFollow")}>End tag following</Button></> : !editing &&
        <Button size="sm" variant="outline" disabled={busy || !grant} onClick={() => setEditing(true)}>Choose a build source</Button>}
    {editing && grant && <>
      <BuildSourceFields pid={pid} grant={grant} value={draft} change={setDraft} buildpacksOffered={buildpacksOffered} />
      {launcherOverride && <p role="alert" className="text-destructive">This function overrides its command or args. Use the Functions API to clear those overrides in the same update as the Buildpacks source.</p>}
      <div className="flex gap-2"><Button size="sm" disabled={busy || !body} onClick={() => action.mutate("save")}>Save source and build</Button>
        <Button size="sm" variant="outline" disabled={action.isPending} onClick={() => { setDraft(saved ?? emptySource); setEditing(false) }}>Cancel edit</Button></div>
    </>}
    {action.isError && <p role="alert" className="text-destructive">{action.error.message}</p>}
  </section>
}

export function FunctionBuilds({ pid, fn, grant, buildpacksOffered, history, refresh, deployments }: {
  pid: string; fn: CloudFunction; grant?: BuildsGrant; buildpacksOffered: boolean
  history: ReturnType<typeof useBuildHistory>; refresh: () => void; deployments: () => void
}) {
  const [logId, setLogId] = useState<string>()
  const s = fn.source
  const source = <SourceActions key={JSON.stringify([s?.linkId, s?.repositoryId, s?.branch, s?.dockerfile, s?.rootDir, s?.autoDeploy, s?.buildMethod])}
    pid={pid} fn={fn} grant={grant} buildpacksOffered={buildpacksOffered} refresh={refresh} />
  // Disconnecting needs no history: where builds were switched off, the history is refused and the source is still there.
  if (history.isError) return <div className="grid gap-4">{s && source}<p role="alert">{history.error.message} <Button variant="outline" size="sm" onClick={() => void history.refetch()}>Try again</Button></p></div>
  if (history.isPending) return <p>Loading builds…</p>
  return <div className="grid gap-4">
    {source}
    <h3 className="text-sm font-medium">Recent builds</h3>
    {!history.data.length ? <p className="text-sm">No builds recorded yet. A request appears here once the branch head is resolved.</p> :
      <ul aria-label="Recent builds" className="grid gap-2">{history.data.map(b => <li key={b.id} className="grid min-w-0 gap-2 border p-3 text-sm">
        <div className="flex flex-wrap items-center gap-2"><StatusBadge status={b.state} /><span>{buildMethodLabel(b)} · {b.trigger} · {timeAgo(b.createdAt)}</span></div>
        <p className="break-all">{b.repository} · {b.branch} · <code title={b.commit}>{b.commit.slice(0, 12)}</code></p>
        {b.reason && <p>{b.reason}</p>}
        {b.digest && <p className="break-all">Output digest: <code>{b.digest}</code></p>}
        {b.deploymentId && <p className="break-all">Deployment: <code>{b.deploymentId}</code>{fn.currentDeployment?.id === b.deploymentId && " · serving"}</p>}
        <div className="flex flex-wrap gap-2"><Button size="sm" variant="outline" aria-expanded={logId === b.id} onClick={() => setLogId(logId === b.id ? undefined : b.id)}>{logId === b.id ? "Hide logs" : "Show build logs"}</Button>
          {b.deploymentId && <Button size="sm" variant="outline" onClick={deployments}>View deployments</Button>}</div>
        {logId === b.id && <AttemptLogs pid={pid} fn={fn.id} build={b.id} />}
      </li>)}</ul>}
  </div>
}
