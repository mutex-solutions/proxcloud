import { useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { Link, useNavigate, useParams } from "react-router-dom"
import { PageHeader } from "@/components/layout/PageHeader"
import { StatusBadge } from "@/components/status-badge"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Textarea } from "@/components/ui/textarea"
import { ApiError, apiFetch } from "@/lib/api"
import { useLocations, useProjectId } from "@/lib/hooks"
import { ChangeView } from "./ChangeView"
import { visibleText } from "./diff"
import { reasonText } from "./reasons"
import {
  codingTaskKey, codingTaskPath, codingTasksKey, isPrivateReadRefusal, MAX_CODING_TEXT, pullUrl, taskState, useCodingChange, useCodingKeys,
  useCodingOptions, useCodingTask, type CodingChange, type CodingTaskDetail,
} from "./useCoding"

export default function CodingTaskPage() {
  const pid = useProjectId()
  const { task = "" } = useParams()
  return <TaskRead key={JSON.stringify([pid, task])} pid={pid} id={task} />
}

function TaskRead({ pid, id }: { pid: string; id: string }) {
  const query = useCodingTask(pid, id)
  const back = `/p/${encodeURIComponent(pid)}/coding`
  const refused = isPrivateReadRefusal(query.error)
  const reload = async () => {
    const result = await query.refetch()
    return result.isSuccess ? result.data : undefined
  }
  const readError = query.error && !refused && (
    <div className="flex flex-wrap items-center gap-2">
      <p role="alert" className="min-w-0 break-words text-sm text-destructive-text">
        {query.data ? "Could not refresh task" : "Could not load task"}: {visibleText(query.error.message)}
      </p>
      <Button type="button" variant="outline" size="sm" disabled={query.isFetching} onClick={() => void reload()}>Retry task read</Button>
    </div>
  )
  if (!query.data || refused) return (
    <>
      <PageHeader title="Coding task" breadcrumb={<Link to={back}>Coding tasks</Link>} />
      {refused && query.error ? <p role="alert">{visibleText(query.error.message)}</p> : readError || <p role="status">Loading task…</p>}
    </>
  )
  return <TaskDetail pid={pid} task={query.data} back={back} updatedAt={query.dataUpdatedAt} readError={readError} reload={reload} />
}

type Draft = { digest: string; title: string }
type TaskAction = { type: "stop" | "delete" } | { type: "draft"; body: Draft } | { type: "messages"; body: { text: string; keyId: string; turn: number } }
const newReview = "The change has moved on. Read the latest change before creating a draft."

function TaskDetail({ pid, task, back, updatedAt, readError, reload }: {
  pid: string; task: CodingTaskDetail; back: string; updatedAt: number; readError: ReactNode; reload: () => Promise<CodingTaskDetail | undefined>
}) {
  const navigate = useNavigate()
  const client = useQueryClient()
  const options = useCodingOptions(pid)
  const locations = useLocations(pid)
  const changeQuery = useCodingChange(pid, task)
  const change = !changeQuery.isError && changeQuery.data?.digest === task.change?.digest ? changeQuery.data : undefined
  const [confirm, setConfirm] = useState<"stop" | "delete">()
  const [draft, setDraft] = useState<string>()
  const [notice, setNotice] = useState("")
  const [savedTitle, setSavedTitle] = useState<Draft>()
  const [refreshingReview, setRefreshingReview] = useState(false)
  const [retryAt, setRetryAt] = useState(0)
  useEffect(() => {
    if (!retryAt) return
    const timer = setTimeout(() => setRetryAt(0), Math.min(2_147_483_647, Math.max(0, retryAt - Date.now())))
    return () => clearTimeout(timer)
  }, [retryAt])
  const busy = useRef(false)
  const action = useMutation({
    gcTime: 0,
    networkMode: "always",
    mutationFn: ({ type, ...args }: TaskAction) => apiFetch<CodingTaskDetail>(codingTaskPath(pid, task.id) + (type === "delete" ? "" : `/${type}`), {
      method: type === "delete" ? "DELETE" : "POST",
      ...args,
    }),
    onSettled: () => { busy.current = false; void client.invalidateQueries({ queryKey: codingTasksKey(pid) }) },
  })
  function send(request: TaskAction) {
    if (busy.current) return
    busy.current = true
    setNotice("")
    if (request.type === "draft") setSavedTitle(request.body)
    action.mutate(request, {
      onSuccess: async (updated) => {
        if (request.type === "delete") { navigate(back, { replace: true }); return }
        const key = codingTaskKey(pid, task.id)
        await client.cancelQueries({ queryKey: key, exact: true })
        // Do not cache a late answer after leaving this task.
        if (client.getQueryState(key)) client.setQueryData(key, updated)
        setConfirm(undefined)
        setDraft(undefined)
      },
      onError: async (error) => {
        if (request.type === "draft" && error instanceof ApiError) {
          const seconds = Number(error.headers?.get("Retry-After"))
          if (error.status === 503 && seconds > 0) setRetryAt(Date.now() + seconds * 1000)
          if (error.status === 409) {
            setDraft(undefined) // discard the warning acknowledgement even if the digest did not change
            setRefreshingReview(true)
            try {
              const details = error.details as { title?: unknown } | undefined
              if (typeof details?.title === "string") setSavedTitle({ digest: request.body.digest, title: details.title })
              const updated = await reload()
              const changed = updated?.change?.digest !== request.body.digest || (await changeQuery.refetch()).data?.digest !== request.body.digest
              setNotice(changed ? newReview : visibleText(error.message))
            } finally {
              setRefreshingReview(false)
            }
            return
          }
        }
        setNotice(visibleText(error.message))
        void reload()
      },
    })
  }

  const state = taskState(task.state)
  const pending = action.isPending || refreshingReview
  const working = !!state.unfinished
  const published = task.state === "published" || !!task.pull
  const agent = options.data?.agents.find((a) => a.id === task.agent)
  const url = pullUrl(task)
  const location = locations.data?.find((item) => item.serviceId === task.serviceId)?.location
  const sandboxSearch = new URLSearchParams(task.sandboxId ? { sandbox: task.sandboxId } : {})
  if (location) sandboxSearch.set("location", location)
  const left = Math.max(0, Math.ceil((Date.parse(task.deadline ?? "") - updatedAt) / 1000))
  const why = published ? "published" : working ? "running" : change?.why
  const blocked = why ? publishBlock(why) : undefined
  const canDraft = !published && !working && !!change?.canPublish
  const retryTitle = savedTitle?.digest === change?.digest ? savedTitle?.title : undefined
  const draftOpen = canDraft && change?.digest === draft
  const inlineError = !confirm && !draftOpen && notice

  return (
    <>
      <PageHeader title={visibleText(task.title)} breadcrumb={<Link className="underline" to={back}>Coding tasks</Link>} actions={
        <>
          {working && <Button variant="outline" disabled={pending} onClick={() => { setNotice(""); setConfirm("stop") }}>Stop</Button>}
          <Button variant="outline" disabled={pending || task.publishing} onClick={() => { setNotice(""); setConfirm("delete") }}>Delete task</Button>
        </>
      } />
      <div className="grid min-w-0 gap-6">
        {!confirm && !draftOpen && readError}
        <div className="grid gap-3">
          <div className="flex flex-wrap items-center gap-3">
            <div role="status"><StatusBadge {...state} /></div>
            {working && Number.isFinite(left) && <span className="text-sm tabular-nums">{Math.floor(left / 60)}m {left % 60}s left</span>}
            {task.sandboxId && <Link className="text-sm underline" to={`/p/${encodeURIComponent(pid)}/sandboxes?${sandboxSearch}`}>View sandbox</Link>}
          </div>
          <dl className="grid gap-3 break-all text-sm sm:grid-cols-2">
            {[["Repository", task.repository.fullName], ["Branch", task.branch], ["Base commit", task.base ?? "Not resolved yet"],
              ["Agent", agent?.title ?? task.agent], ["Model", task.model ?? "Default"]].map(([label, value]) => (
              <div key={label}><dt className="text-muted-foreground">{label}</dt><dd><bdi>{visibleText(value)}</bdi></dd></div>
            ))}
          </dl>
          {task.reason && <p className="break-words rounded-md border bg-muted/30 p-3 text-sm">{reasonText(visibleText(task.reason))}</p>}
          {task.error && <div className="grid min-w-0 gap-1 text-sm" role="group" aria-label="Error output of the agent">
            <p className="text-muted-foreground">Error output of the agent</p>
            <p className="whitespace-pre-wrap break-words rounded-md border p-3 font-mono text-xs" dir="auto">{visibleText(task.error)}</p>
          </div>}
        </div>
        {!!task.messages?.length && <section className="grid min-w-0 gap-3" aria-label="Messages">
          <h2 className="font-semibold">Messages</h2>
          <ol className="grid gap-3">
            {task.messages.map((m, i) => (
              <li key={i} className="min-w-0 rounded-md border p-3 text-sm">
                <div className="mb-1 text-muted-foreground">{m.from === "person" ? "Person" : "Agent"} · Turn {m.turn}</div>
                <p className="whitespace-pre-wrap break-words" dir="auto">{visibleText(m.text)}</p>
              </li>
            ))}
          </ol>
        </section>}
        <section className="grid min-w-0 gap-3" aria-label="Change">
          <h2 className="font-semibold">Change</h2>
          {task.change && (change ? <ChangeView key={change.digest} change={change} unfinished={change.turn !== task.turn || task.state === "stopped" || task.state === "failed"} /> :
            changeQuery.isFetching ? <p role="status">Loading change…</p> : <div className="flex flex-wrap items-center gap-2">
              <p role="status" className="text-sm">{changeQuery.isError ? visibleText(changeQuery.error.message) : "A newer change is available."}</p>
              <Button variant="outline" size="sm" onClick={async () => {
                if ((await reload())?.change?.digest === task.change?.digest) void changeQuery.refetch()
              }}>Reload change</Button>
            </div>)}
          {!task.change && <p className="text-sm text-muted-foreground">No saved change yet.</p>}
          {task.pull ? <div className="grid gap-1 text-sm">
            {task.pull.number === 0 && <p>GitHub offers no draft pull requests for this repository. The branch is ready.</p>}
            {task.pull.baseMoved && <p>The base branch moved since this task started.</p>}
            {url && <a className="w-fit underline" href={url} target="_blank" rel="noreferrer">{task.pull.number ? `View pull request #${task.pull.number}` : "View branch on GitHub"}</a>}
          </div> : <div className="flex flex-wrap items-center gap-2">
            <Button disabled={!canDraft || pending} onClick={() => { setNotice(""); setDraft(change?.digest) }}>{task.publishing ? "Retry draft pull request" : "Create draft pull request"}</Button>
            {blocked && <p className="text-sm text-muted-foreground">{blocked}</p>}
            {task.publishing && <p className="text-sm">Publication is in progress. Retry with the same title and change if needed.</p>}
          </div>}
        </section>
        {inlineError && <p role="alert" className="text-sm text-destructive-text">{inlineError}</p>}
        {!published && !working && !task.publishing && <FollowUp key={task.turn} pid={pid} task={task} options={options} keyKinds={agent?.keyKinds ?? []} pending={pending} send={send} />}
      </div>
      {confirm && (
        <Dialog open onOpenChange={(open) => { if (!open && !pending) { setConfirm(undefined); setNotice("") } }}>
          <DialogContent>
            <DialogHeader>
              <DialogTitle>{confirm === "stop" ? "Stop this run?" : "Delete this task?"}</DialogTitle>
              <DialogDescription>{confirm === "stop" ? "The current run ends. Any saved change stays available to review." : "Messages and the saved change are deleted. The branch and pull request at GitHub stay."}</DialogDescription>
            </DialogHeader>
            {notice && <p role="alert" className="text-sm text-destructive-text">{notice}</p>}
            {readError}
            <DialogFooter>
              <Button variant="outline" autoFocus disabled={pending} onClick={() => { setConfirm(undefined); setNotice("") }}>Cancel</Button>
              <Button variant="destructive" disabled={pending} onClick={() => send({ type: confirm })}>{confirm === "stop" ? "Stop run" : "Delete task"}</Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}
      {draftOpen && change && <DraftDialog key={change.digest} task={task} change={change} retryTitle={retryTitle} pending={pending} wait={!!retryAt} error={notice}
        readError={readError} close={() => { setDraft(undefined); setNotice("") }} send={send} />}
    </>
  )
}

function publishBlock(why: string) {
  switch (why) {
    case "empty": return "There are no changes to publish."
    case "workflow": return "Workflow files cannot be published here. Download the patch instead."
    case "running": return "Wait for the run to finish before publishing."
    case "published": return "This task is already published."
    case "suspended": return "This project is suspended. Ask your operator to restore it."
    default: return `Publication is unavailable (${visibleText(why)}).`
  }
}

function DraftDialog({ task, change, retryTitle, pending, wait, error, readError, close, send }: {
  task: CodingTaskDetail; change: CodingChange; retryTitle?: string; pending: boolean; wait: boolean; error: string; readError: ReactNode; close: () => void; send: (request: TaskAction) => void
}) {
  const id = useId()
  const [title, setTitle] = useState(retryTitle ?? task.title)
  const [checked, setChecked] = useState(false)
  const valid = !!title.trim() && [...title].length <= 200 && !/[\p{Cc}\p{Zl}\p{Zp}]/u.test(title)
  return (
    <Dialog open onOpenChange={(open) => !open && !pending && close()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Create draft pull request</DialogTitle>
          <DialogDescription className="break-words">The portal makes the branch <code>{visibleText(`proxcloud/${task.id}`)}</code> and a draft pull request in {visibleText(task.repository.fullName)}. Nothing is merged.</DialogDescription>
        </DialogHeader>
        <form className="grid gap-3" onSubmit={(e) => {
          e.preventDefault()
          if (valid && !pending && !wait && (!change.warnings.length || checked)) send({ type: "draft", body: { digest: change.digest, title } })
        }}>
          <div className="grid gap-2">
            <Label htmlFor={id}>Pull request title</Label>
            <Input id={id} value={title} onChange={(e) => setTitle(e.target.value)} disabled={pending} readOnly={!!task.publishing && retryTitle !== undefined} required />
          </div>
          {change.warnings.length > 0 && <label className="flex items-start gap-2 text-sm">
            <input type="checkbox" className="mt-0.5 size-4 shrink-0" checked={checked} onChange={(e) => setChecked(e.target.checked)} />
            I have read the warnings.
          </label>}
          {error && <p role="alert" className="text-sm text-destructive-text">{error}</p>}
          {readError}
          {wait && <p className="text-sm">Wait before retrying this draft.</p>}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={pending} onClick={close}>Cancel</Button>
            <Button type="submit" disabled={!valid || !!wait || pending || !!change.warnings.length && !checked}>Create draft pull request</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

function FollowUp({ pid, task, options, keyKinds, pending, send }: { pid: string; task: CodingTaskDetail; options: ReturnType<typeof useCodingOptions>; keyKinds: string[]; pending: boolean; send: (request: TaskAction) => void }) {
  const id = useId()
  const keys = useCodingKeys(pid)
  const [text, setText] = useState("")
  const [keyId, setKeyId] = useState(task.keyId)
  const fitting = keys.data?.filter((key) => keyKinds.includes(key.kind)) ?? []
  const unread = [options, keys].filter((q) => !q.data)
  const savedKey = fitting.some((key) => key.id === keyId)
  const tooLong = new TextEncoder().encode(text).length > MAX_CODING_TEXT
  const disabled = pending || !!task.sandboxId || !savedKey || !text.trim() || tooLong
  function submit(e: FormEvent) {
    e.preventDefault()
    if (!disabled) send({ type: "messages", body: { text, keyId, turn: task.turn } })
  }
  return (
    <form className="grid gap-3 rounded-md border p-3" onSubmit={submit}>
      <Label htmlFor={`${id}-text`}>Follow-up message</Label>
      <Textarea id={`${id}-text`} value={text} onChange={(e) => setText(e.target.value)} />
      <div className="grid gap-2">
        <Label htmlFor={`${id}-key`}>Model key</Label>
        <select id={`${id}-key`} className="min-w-0 max-w-full rounded-md border bg-background px-2 py-1.5 text-sm sm:w-fit" value={savedKey ? keyId : ""} onChange={(e) => setKeyId(e.target.value)}>
          <option value="" disabled>Choose a model key</option>
          {fitting.map((key) => <option key={key.id} value={key.id}>{visibleText(key.name)}</option>)}
        </select>
      </div>
      {tooLong && <p className="text-sm">A message can be at most 32 KiB.</p>}
      {task.sandboxId && <p className="text-sm">The last sandbox is still being removed. Wait before sending a follow-up.</p>}
      {options.data && keys.data ? !fitting.length && <p className="text-sm">Add a compatible model key from Coding tasks to send a follow-up.</p>
        : unread.some((q) => q.isError) ? (
          <div className="flex flex-wrap items-center gap-2">
            <p role="alert" className="text-sm text-destructive-text">The model keys could not be loaded.</p>
            <Button type="button" variant="outline" size="sm" onClick={() => unread.forEach((q) => void q.refetch())}>Retry</Button>
          </div>
        ) : <p role="status" className="text-sm">Loading model keys…</p>}
      <Button type="submit" className="w-fit" disabled={disabled}>Send follow-up</Button>
    </form>
  )
}
