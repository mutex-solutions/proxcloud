// The form of a new coding task. It is mounted when it opens and gone when it closes, so nothing typed stays behind.
import { useId, useRef, useState } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { Plus } from "lucide-react"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Textarea } from "@/components/ui/textarea"
import { createOnce } from "@/lib/create-key"
import { fmtRate } from "@/lib/format"
import { grantedRepos } from "@/lib/function-builds"
import { useProjectServices } from "@/lib/hooks"
import { BranchField } from "@/pages/platform/BuildSourceFields"
import { useGitHubGrant } from "@/pages/platform/useFunctionBuilds"
import { HOURS_PER_MONTH, monthlyPrice, usePricePreview } from "@/pages/servers/serverFields"
import { AddKeyForm } from "./CodingKeys"
import { codingPath, codingTasksKey, MAX_CODING_TEXT as MAX_TEXT, sandboxShape, useCodingKeys, type CodingOptions, type CodingTask } from "./useCoding"

const PRICED = "coding-sandbox" // names the one row of the price preview

export function NewCodingTaskDialog({ pid, options, onClose, onStarted }: {
  pid: string
  options: CodingOptions
  onClose: () => void
  onStarted: () => void
}) {
  const id = useId()
  const qc = useQueryClient()
  const keys = useCodingKeys(pid)
  const grant = useGitHubGrant(pid, "agents")
  const [repositoryId, setRepositoryId] = useState("")
  const [branchName, setBranchName] = useState<string>()
  const [chosenPlace, setChosenPlace] = useState(options.places?.[0])
  const [agentId, setAgentId] = useState("")
  const [keyId, setKeyId] = useState("")
  const [addingKey, setAddingKey] = useState(false)
  const [modelInput, setModel] = useState("")
  const [minutes, setMinutes] = useState(String(options.minutes.default))
  const [text, setText] = useState("")

  // What is chosen counts only while it is still offered, and nothing takes its place by itself: the next Start would be
  // another task. Without a choice a single offer needs none.
  const pick = <T,>(offered: T[], chosen: string, idOf: (x: T) => string) =>
    chosen ? offered.find((x) => idOf(x) === chosen) : offered.length === 1 ? offered[0] : undefined
  const repositories = options.repositories ?? []
  const repository = pick(repositories, repositoryId, (r) => String(r.id))
  const branch = branchName ?? repository?.defaultBranch ?? ""
  const linkId = grantedRepos(grant.data, "agents").find((r) => r.id === repository?.id)?.linkId
  const places = options.places ?? []
  const place = places.find((p) => p.serviceId === chosenPlace?.serviceId)
  const agents = options.agents.filter((a) => place?.agents?.includes(a.id))
  const agent = pick(agents, agentId, (a) => a.id)
  const model = agent?.modelFixed ? "" : modelInput
  const fitting = (keys.data ?? []).filter((k) => agent?.keyKinds.includes(k.kind))
  const key = pick(fitting, keyId, (k) => k.id)
  const kinds = options.keyKinds.filter((k) => agent?.keyKinds.includes(k.id))

  // The text is sent as it was typed: its first line becomes the title, and a blank one keeps the title free of it.
  const bytes = new TextEncoder().encode(text).length
  const limit = Number(minutes)
  const limitOk = Number.isInteger(limit) && limit >= options.minutes.min && limit <= options.minutes.max
  const modelOk = agent?.modelRequired ? /^[^\s/]+\/\S+$/.test(model.trim()) : !/\s/.test(model.trim())
  const modelWrong = !!model.trim() && !modelOk
  const ready = !!place && !!repository && !!branch.trim() && !!agent && !!key && modelOk && limitOk && !!text.trim() && bytes <= MAX_TEXT && !addingKey

  const services = useProjectServices(pid)
  const shape = agent && sandboxShape(options, services.data?.find((s) => s.id === place?.serviceId), agent.id)
  const prices = usePricePreview(pid, place && { serviceId: place.serviceId, region: "" }, agent && shape ? [{
    resourceId: PRICED, resourceType: "sandbox",
    values: {
      template: agent.id, vcpus: shape.cpu, ram_gb: shape.memoryGiB, status: "RUNNING",
      ...(shape.gpu ? { gpu_model: shape.gpu.model, gpu_count: shape.gpu.count } : {}),
    },
  }] : [])
  const price = prices.data?.get(PRICED)
  const month = monthlyPrice(price)

  // The button is disabled one render after the click: the second click of a double click comes before that.
  const sending = useRef(false)
  // Of this form only: the same content in a form opened anew is meant as another task.
  const [unsettled] = useState(() => new Map<string, string>())
  const refresh = () => qc.invalidateQueries({ queryKey: codingTasksKey(pid) })
  const start = useMutation({
    gcTime: 0, // the request holds the text: it goes with the form
    networkMode: "always", // without a connection it fails now: a queued one would start after the form is closed
    mutationFn: (body: Record<string, unknown>) => createOnce<CodingTask>(`${codingPath(pid)}/tasks`, { method: "POST", body }, unsettled),
    onSuccess: () => { void refresh() }, // not waited for: a read does wait for the connection
    onError: () => { void refresh() }, // the task may have been made although its answer was lost
    onSettled: () => { sending.current = false },
  })
  // onStarted is given to this call, so it does not run once the form is gone.
  const send = () => {
    if (sending.current || !ready) return
    sending.current = true
    // What the form filled in by itself is a choice from now on: sent again, it is the same task or none.
    setRepositoryId(String(repository.id))
    setBranchName(branch)
    setAgentId(agent.id)
    setKeyId(key.id)
    start.mutate({
      // Also when it is the only one offered: without it the API counts the locations that are switched off too.
      serviceId: place.serviceId,
      repositoryId: repository.id, branch: branch.trim(), agent: agent.id,
      ...(model.trim() ? { model: model.trim() } : {}),
      keyId: key.id, minutes: limit, text,
    }, { onSuccess: onStarted })
  }

  return (
    <Dialog open onOpenChange={(open) => !open && !start.isPending && onClose()}>
      <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto sm:max-w-xl">
        <DialogHeader>
          <DialogTitle>New coding task</DialogTitle>
          <DialogDescription>The agent works on a copy of the repository. Nothing reaches GitHub until you have read the change.</DialogDescription>
        </DialogHeader>
        <div className="grid gap-4">
          <div className="grid gap-2">
            <Label htmlFor={`${id}-repository`}>Repository</Label>
            <Select value={repository ? String(repository.id) : ""} onValueChange={(v) => { setRepositoryId(v); setBranchName(undefined) }}>
              <SelectTrigger id={`${id}-repository`}><SelectValue placeholder="Choose a repository" /></SelectTrigger>
              <SelectContent>{repositories.map((r) => <SelectItem key={r.id} value={String(r.id)}>{r.fullName}</SelectItem>)}</SelectContent>
            </Select>
            <BranchField
              id={`${id}-branch`} pid={pid} purpose="agents" linkId={linkId} repositoryId={repository?.id}
              defaultBranch={repository?.defaultBranch} value={branch} onChange={setBranchName}
            />
          </div>
          {(places.length > 1 || !place) && (
            <div className="grid gap-2">
              <Label htmlFor={`${id}-place`}>Location</Label>
              <Select value={place?.serviceId ?? ""} onValueChange={(v) => setChosenPlace(places.find((p) => p.serviceId === v))}>
                <SelectTrigger id={`${id}-place`}><SelectValue placeholder="Choose a location" /></SelectTrigger>
                <SelectContent>{places.map((p) => <SelectItem key={p.serviceId} value={p.serviceId}>{p.name}</SelectItem>)}</SelectContent>
              </Select>
              {!place && (
                <p role="alert" className="text-sm text-destructive-text wrap-anywhere">
                  {chosenPlace?.name} is not offered any more. A start in another location is a new task.
                </p>
              )}
            </div>
          )}
          <div className="grid gap-2">
            <Label htmlFor={`${id}-agent`}>Agent</Label>
            <Select value={agent?.id ?? ""} onValueChange={(v) => { setAgentId(v); setKeyId(""); setModel(""); setAddingKey(false) }}>
              <SelectTrigger id={`${id}-agent`}><SelectValue placeholder="Choose an agent" /></SelectTrigger>
              <SelectContent>{agents.map((a) => <SelectItem key={a.id} value={a.id}>{a.title}</SelectItem>)}</SelectContent>
            </Select>
          </div>
          {agent && (
            <>
              <div className="grid gap-2">
                <Label htmlFor={`${id}-key`}>Model key</Label>
                <div className="flex gap-2">
                  <Select value={key?.id ?? ""} disabled={!fitting.length} onValueChange={setKeyId}>
                    <SelectTrigger id={`${id}-key`} className="min-w-0 flex-1">
                      <SelectValue placeholder={fitting.length ? "Choose a key" : "No key fits this agent"} />
                    </SelectTrigger>
                    <SelectContent>{fitting.map((k) => <SelectItem key={k.id} value={k.id}>{k.name}</SelectItem>)}</SelectContent>
                  </Select>
                  <Button type="button" variant="outline" disabled={addingKey} onClick={() => setAddingKey(true)}><Plus aria-hidden="true" /> Add key</Button>
                </div>
                {keys.error && <p role="alert" className="text-sm text-destructive-text">{keys.error.message}</p>}
              </div>
              {addingKey && (
                <div className="border p-4">
                  <AddKeyForm key={agent.id} pid={pid} kinds={kinds} onSaved={(k) => { setKeyId(k.id); setAddingKey(false) }} onCancel={() => setAddingKey(false)} />
                </div>
              )}
              {!agent.modelFixed && (
                <div className="grid gap-2">
                  <Label htmlFor={`${id}-model`}>{agent.modelRequired ? "Model" : "Model (optional)"}</Label>
                  <Input
                    id={`${id}-model`} value={model} maxLength={100} autoComplete="off" spellCheck={false} required={agent.modelRequired}
                    onChange={(e) => setModel(e.target.value)} placeholder={agent.modelRequired ? "provider/model" : "The agent's own choice"}
                    aria-invalid={modelWrong} aria-describedby={`${id}-model-hint`}
                  />
                  <p id={`${id}-model-hint`} className={modelWrong ? "text-xs text-destructive-text" : "text-xs text-muted-foreground"}>
                    {modelWrong && !agent.modelRequired ? "The name of a model has no spaces." : agent.modelRequired ? "Written as provider/model, for example deepseek/deepseek-chat." : "Leave it empty for the agent's own choice."}
                  </p>
                </div>
              )}
            </>
          )}
          <div className="grid gap-2">
            <Label htmlFor={`${id}-minutes`}>Time limit (minutes)</Label>
            <Input
              id={`${id}-minutes`} type="number" min={options.minutes.min} max={options.minutes.max} value={minutes}
              onChange={(e) => setMinutes(e.target.value)} aria-invalid={!limitOk} aria-describedby={`${id}-minutes-hint`}
            />
            <p id={`${id}-minutes-hint`} className="text-xs text-muted-foreground">From {options.minutes.min} to {options.minutes.max} minutes.</p>
          </div>
          <div className="grid gap-2">
            <Label htmlFor={`${id}-text`}>Task</Label>
            <Textarea
              id={`${id}-text`} className="max-h-72 min-h-32" value={text} onChange={(e) => setText(e.target.value)}
              placeholder="Say what should change, where, and how to check it." aria-invalid={bytes > MAX_TEXT} aria-describedby={`${id}-text-size`}
            />
            <p id={`${id}-text-size`} role="status" className={bytes > MAX_TEXT ? "text-xs text-destructive-text" : "text-xs text-muted-foreground"}>
              {bytes > MAX_TEXT * 0.9 && `${bytes.toLocaleString("en-US")} of ${MAX_TEXT.toLocaleString("en-US")} bytes used.`}
            </p>
          </div>
          <div className="grid gap-1 border p-3 text-sm" role="group" aria-label="Cost and limits">
            {shape ? (
              <p>
                Sandbox: {shape.cpu} vCPU, {shape.memoryGiB} GiB memory{shape.gpu && `, ${shape.gpu.count}× ${shape.gpu.model}`}
                {month !== undefined && `, about ${fmtRate(month / HOURS_PER_MONTH, price?.currency || "USD")} per hour while it runs`}.
              </p>
            ) : agent && !services.isLoading && <p>The size and price of the sandbox are not known now.</p>}
            {limitOk && <p>The agent is stopped after {limit} minutes.</p>}
            <p>Your model vendor bills you for the model.</p>
          </div>
          {start.error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">{start.error.message}</p>}
        </div>
        <DialogFooter>
          <Button variant="outline" disabled={start.isPending} onClick={onClose}>Cancel</Button>
          <Button disabled={!ready || start.isPending} onClick={send}>
            {start.isPending ? "Starting…" : "Start"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
