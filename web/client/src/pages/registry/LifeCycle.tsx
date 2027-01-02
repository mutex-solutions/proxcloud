// Life cycle rules of the container registry: the policies, a preview before a save, and the last runs.
import { useId, useState } from "react"
import { useInfiniteQuery, useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { ChevronRight, Plus, Trash2, TriangleAlert } from "lucide-react"

import { LoadMore } from "@/components/load-more"
import { LoadError } from "@/components/load-error"
import { Alert, AlertDescription } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { ApiError, apiFetch, apiFetchEnvelope, type Paging } from "@/lib/api"
import { fmtDateTime } from "@/lib/format"
import type {
  RegistryLifecycleDocument, RegistryLifecyclePolicy, RegistryLifecyclePreview, RegistryLifecycleRule,
  RegistryLifecycleRun, RegistryLifecycleRunDetails, RegistryLifecycleRunLine, RegistryLifecycleSettings,
} from "@/lib/types"
import { useLifecycle, useManageRegistry, type RegistryTarget } from "./useRegistry"

// Said beside the policies: the page cannot know what a cluster still runs from its own node.
export const CLUSTER_WARNING =
  "We cannot see which images run in your clusters. A pod that starts from an image on its node does not ask the registry, so such an image can look unused. Protect the tags you need for restarts and rollbacks. Naming an image by digest in your YAML does not keep it here."

const OUTCOMES: Record<NonNullable<RegistryLifecycleRunLine["status"]>, string> = {
  deleted: "deleted",
  gone: "gone already",
  kept: "kept (changed or pulled meanwhile)",
  unknown: "not known (looked at again in the next run)",
  cancelled: "cancelled (not attempted)",
}
const plural = (n: number, word: string) => `${n} ${word}${n === 1 ? "" : "s"}`
const listText = (items?: string[]) => (items ?? []).join(", ")
const splitList = (text: string) => text.split(",").map((s) => s.trim()).filter(Boolean)
const countText = (items: Record<string, number> | null) =>
  Object.entries(items ?? {}).map(([reason, n]) => `${n} ${reason}`).join("; ") || "0"
const offsetPath = (path: string, offset: number) => `${path}${path.includes("?") ? "&" : "?"}offset=${offset}`
const nextOffset = (paging?: Paging) =>
  paging && paging.offset + paging.limit < paging.total ? paging.offset + paging.limit : undefined
const numberOrUndefined = (v: string) => v === "" ? undefined : Number(v)
const invalidLimit = (n: number | undefined, max: number) => n !== undefined && (!Number.isInteger(n) || n < 1 || n > max)
const stars = (pattern: string) => pattern.split("*").length - 1
// Early feedback for missing fields and limits; the server checks the full pattern grammar.
function policyProblem(policy: RegistryLifecyclePolicy): string | undefined {
  if (!policy.repositories.trim()) return "Enter a repository name or pattern (use * for the project's default)."
  if (stars(policy.repositories) > 4) return "A repository pattern has at most four * signs."
  const protect = policy.protect ?? []
  if (protect.length > 20) return "A policy takes at most 20 protected patterns."
  const badProtect = protect.find((t) => stars(t) > 4)
  if (badProtect !== undefined) return `Protected pattern "${badProtect}" has more than four * signs.`
  const rules = policy.rules ?? []
  if (rules.length > 10) return "A policy takes at most 10 rules."
  for (const [i, r] of rules.entries()) {
    if (!r.tags.trim()) return `Rule ${i + 1} needs a tag pattern.`
    if (stars(r.tags) > 4) return `Rule ${i + 1}: a tag pattern has at most four * signs.`
    if (r.olderThanDays === undefined && r.notPulledDays === undefined && r.keepNewest === undefined) return `Rule ${i + 1} needs at least one limit.`
    if (invalidLimit(r.olderThanDays, 3650)) return `Rule ${i + 1} older than: 1 to 3,650 whole days.`
    if (invalidLimit(r.notPulledDays, 3650)) return `Rule ${i + 1} not pulled for: 1 to 3,650 whole days.`
    if (invalidLimit(r.keepNewest, 10000)) return `Rule ${i + 1} keep newest: a whole number from 1 to 10,000.`
  }
  return undefined
}

function RuleEditor({ index, rule, onChange, onRemove, readOnly }: { index: number; rule: RegistryLifecycleRule; onChange: (r: RegistryLifecycleRule) => void; onRemove: () => void; readOnly: boolean }) {
  const id = useId()
  const num = (key: "olderThanDays" | "notPulledDays" | "keepNewest") => (v: string) => onChange({ ...rule, [key]: numberOrUndefined(v) })
  return (
    <fieldset className="grid gap-3 border p-3">
      <legend className="text-sm font-medium">Rule {index + 1}</legend>
      <div className="grid gap-3 sm:grid-cols-2">
        <div className="grid gap-2">
          <Label htmlFor={`${id}-tags`}>Tags</Label>
          <Input id={`${id}-tags`} value={rule.tags} placeholder="pr-* or *" onChange={(e) => onChange({ ...rule, tags: e.target.value })} readOnly={readOnly} className="font-mono" autoComplete="off" aria-describedby={`${id}-tags-help`} />
          <p id={`${id}-tags-help`} className="text-xs text-muted-foreground">A tag name or pattern with * (at most four).</p>
        </div>
        <div className="grid gap-2">
          <Label htmlFor={`${id}-older`}>Older than (days)</Label>
          <Input id={`${id}-older`} type="number" min={1} max={3650} value={rule.olderThanDays ?? ""} onChange={(e) => num("olderThanDays")(e.target.value)} readOnly={readOnly} />
        </div>
        <div className="grid gap-2">
          <Label htmlFor={`${id}-pulled`}>Not pulled for (days)</Label>
          <Input id={`${id}-pulled`} type="number" min={1} max={3650} value={rule.notPulledDays ?? ""} onChange={(e) => num("notPulledDays")(e.target.value)} readOnly={readOnly} />
        </div>
        <div className="grid gap-2">
          <Label htmlFor={`${id}-newest`}>Keep newest</Label>
          <Input id={`${id}-newest`} type="number" min={1} max={10000} value={rule.keepNewest ?? ""} onChange={(e) => num("keepNewest")(e.target.value)} readOnly={readOnly} />
        </div>
      </div>
      <p className="text-xs text-muted-foreground">A tag goes when every limit given is met; set at least one. Keep newest alone deletes all but the newest N. Days: 1 to 3,650; keep newest: 1 to 10,000.</p>
      {!readOnly && (
        <div>
          <Button type="button" variant="ghost" size="sm" onClick={onRemove} aria-label={`Remove rule ${index + 1}`}>
            <Trash2 aria-hidden="true" /> Remove rule
          </Button>
        </div>
      )}
    </fieldset>
  )
}

type PolicyEditorProps = {
  mirror?: boolean
  title: string
  policy: RegistryLifecyclePolicy
  onChange: (policy: RegistryLifecyclePolicy) => void
  onRemove: () => void
  onMoveUp?: () => void
  onMoveDown?: () => void
  readOnly: boolean
}

function PolicyEditor({ title, policy, onChange, onRemove, onMoveUp, onMoveDown, readOnly, mirror }: PolicyEditorProps) {
  const id = useId()
  const rules = policy.rules ?? []
  const problem = policyProblem(policy)
  // The text as typed: written back from the list, a comma that ends it would disappear. It counts only while it says what the policy says.
  const [typed, setTyped] = useState("")
  const protectText = listText(splitList(typed)) === listText(policy.protect) ? typed : listText(policy.protect)
  return (
    <section className="space-y-4 border bg-card p-4" aria-label={title}>
      <div className="flex flex-wrap items-start justify-between gap-2">
        <h3 className="min-w-0 font-semibold wrap-anywhere">{title}</h3>
        {!readOnly && !mirror && (
          <div className="flex flex-wrap gap-1">
            <Button type="button" variant="ghost" size="sm" onClick={onMoveUp} disabled={!onMoveUp} aria-label={`Move up ${title}`}>Move up</Button>
            <Button type="button" variant="ghost" size="sm" onClick={onMoveDown} disabled={!onMoveDown} aria-label={`Move down ${title}`}>Move down</Button>
            <Button type="button" variant="ghost" size="sm" onClick={onRemove} aria-label={`Remove ${title}`}>
              <Trash2 aria-hidden="true" /> Remove
            </Button>
          </div>
        )}
      </div>
      {mirror ? <p className="text-sm text-muted-foreground">Only cached tags from this upstream. Remove all rules to switch cleanup off. Cleanup pauses when the mirror cannot fetch.</p> : <div className="grid gap-2 sm:max-w-sm">
        <Label htmlFor={`${id}-repos`}>Repositories</Label>
        <Input id={`${id}-repos`} value={policy.repositories} placeholder="ci/* or *" onChange={(e) => onChange({ ...policy, repositories: e.target.value })} readOnly={readOnly} className="font-mono" autoComplete="off" />
        <p className="text-xs text-muted-foreground">
          A repository name or a pattern with * (at most four). The first matching policy wins. Keep * below the policies for specific repositories.
        </p>
      </div>}
      <div className="grid gap-2 sm:max-w-xl">
        <Label htmlFor={`${id}-protect`}>Protected tags</Label>
        <Input
          id={`${id}-protect`} value={protectText} placeholder="latest, v*"
          onChange={(e) => { setTyped(e.target.value); onChange({ ...policy, protect: splitList(e.target.value) }) }} readOnly={readOnly} className="font-mono" autoComplete="off"
        />
        <p className="text-xs text-muted-foreground">Tags that this policy never deletes. Separate them with commas.</p>
      </div>
      <p className="border-l-2 border-primary pl-3 text-sm">{CLUSTER_WARNING}</p>
      {problem && <p role="alert" className="text-xs text-destructive-text">{problem}</p>}
      <div className="space-y-3">
        {rules.map((rule, i) => (
          <RuleEditor
            key={i} index={i} rule={rule} readOnly={readOnly}
            onChange={(r) => onChange({ ...policy, rules: rules.map((x, j) => (j === i ? r : x)) })}
            onRemove={() => onChange({ ...policy, rules: rules.filter((_, j) => j !== i) })}
          />
        ))}
        {rules.length === 0 && <p className="text-sm text-muted-foreground">Off: no rule here deletes anything.</p>}
        {!readOnly && rules.length < 10 && (
          <Button type="button" variant="outline" size="sm" onClick={() => onChange({ ...policy, rules: [...rules, { tags: "*", olderThanDays: 30 }] })}>
            <Plus aria-hidden="true" /> Add rule
          </Button>
        )}
      </div>
    </section>
  )
}

const runText = (run: RegistryLifecycleRun) =>
  `${fmtDateTime(run.startedAt)} (${run.status}): ${run.deleted} deleted, ${run.gone} gone already, ${run.kept} kept, ${run.unknown} not known`

function useRunPages<T>(pid: string, target: RegistryTarget, run?: string) {
  const path = `/project/${pid}/registry/lifecycle/runs${run ? `/${encodeURIComponent(run)}` : ""}${target.search}`
  return useInfiniteQuery({
    queryKey: ["registry", pid, "lifecycle", "runs", run, ...target.key],
    queryFn: ({ pageParam }) => apiFetchEnvelope<T>(offsetPath(path, pageParam), { cloud: target.cloud }),
    initialPageParam: 0,
    getNextPageParam: (last) => nextOffset(last.paging),
  })
}

function RunLines({ pid, target, run }: { pid: string; target: RegistryTarget; run: string }) {
  const lines = useRunPages<RegistryLifecycleRunDetails>(pid, target, run)
  const rows = lines.data?.pages.flatMap((page) => page.data?.lines ?? []) ?? []
  if (lines.isPending) return <p role="status" className="border-t bg-background p-4 text-sm text-muted-foreground">Loading run…</p>
  return (
    <div className="border-t bg-background p-4">
      {lines.error && <LoadError subject="run lines" error={lines.error} retry={() => void (lines.isFetchNextPageError ? lines.fetchNextPage() : lines.refetch())} />}
      {rows.length === 0 ? !lines.error && <p className="text-sm text-muted-foreground">No lines in this run.</p> : (
        <ul aria-label={`Lines of run ${run}`} className="divide-y text-sm">
          {rows.map((line, i) => (
            <li key={`${line.repository}:${line.tag}:${i}`} className="py-2">
              <span className="font-mono wrap-anywhere">{line.repository}:{line.tag}</span>{" "}
              <span className="text-muted-foreground">— {line.status ? OUTCOMES[line.status] : "not attempted yet"}</span>
            </li>
          ))}
        </ul>
      )}
      <LoadMore hasNextPage={lines.hasNextPage} isFetching={lines.isFetchingNextPage} onClick={() => void lines.fetchNextPage()} count={rows.length} noun="line" />
    </div>
  )
}

function Runs({ pid, target }: { pid: string; target: RegistryTarget }) {
  const runs = useRunPages<RegistryLifecycleRun[]>(pid, target)
  const rows = runs.data?.pages.flatMap((page) => page.data ?? []) ?? []
  // The newest run opens by itself so its deleted tags show without a click.
  const [open, setOpen] = useState<string | null | undefined>(undefined)
  const expanded = open === undefined ? (rows[0]?.id ?? null) : open
  return (
    <section className="space-y-3" aria-label="Last runs">
      <h3 className="font-semibold">Last runs</h3>
      {runs.error && <LoadError subject="runs" error={runs.error} retry={() => void (runs.isFetchNextPageError ? runs.fetchNextPage() : runs.refetch())} />}
      {runs.isPending && <p role="status" className="text-sm text-muted-foreground">Loading runs…</p>}
      {runs.data && rows.length === 0 && (
        <p className="text-sm text-muted-foreground">No runs yet. Runs happen about once a day and no sooner than an hour after a change.</p>
      )}
      {rows.length > 0 && (
        <ul aria-label="Runs" className="divide-y border bg-card">
          {rows.map((run) => {
            const shown = expanded === run.id
            return (
              <li key={run.id}>
                <Button
                  type="button" variant="ghost"
                  className="h-auto w-full justify-start py-3 text-left font-sans text-sm tracking-normal whitespace-normal normal-case"
                  aria-expanded={shown} onClick={() => setOpen(shown ? null : run.id)}
                >
                  <ChevronRight className={shown ? "rotate-90" : undefined} aria-hidden="true" />
                  <span>{runText(run)}</span>
                </Button>
                {shown && <RunLines pid={pid} target={target} run={run.id} />}
              </li>
            )
          })}
        </ul>
      )}
      <LoadMore hasNextPage={runs.hasNextPage} isFetching={runs.isFetchingNextPage} onClick={() => void runs.fetchNextPage()} count={rows.length} noun="run" />
    </section>
  )
}

type Draft = { document: RegistryLifecycleDocument; original: RegistryLifecycleDocument; revision: number }
type Preview = RegistryLifecyclePreview & {
  document: RegistryLifecycleDocument
  total: number
  next?: number
}

export function LifeCycle({ pid, target }: { pid: string; target: RegistryTarget }) {
  const qc = useQueryClient()
  const canManage = useManageRegistry(pid)
  const lifecycle = useLifecycle(pid, target)
  const state = lifecycle.data
  const [draft, setDraft] = useState<Draft>()
  const [saved, setSaved] = useState<number | null>(null)
  const doc = draft?.document ?? state?.document

  const runPreview = useMutation({
    mutationFn: async ({ document, previous }: { document: RegistryLifecycleDocument; previous?: Preview }): Promise<Preview> => {
      const answer = await apiFetchEnvelope<RegistryLifecyclePreview>(
        offsetPath(`/project/${pid}/registry/lifecycle/preview${target.search}`, previous?.next ?? 0),
        { method: "POST", cloud: target.cloud, body: { document } },
      )
      if (!answer.data || !answer.paging) throw new Error("The registry did not return a preview. Try again.")
      return {
        ...answer.data, document, total: answer.paging.total, next: nextOffset(answer.paging),
        lines: [...(previous?.lines ?? []), ...answer.data.lines],
      }
    },
  })
  // Only the current mutation can supply a result, and it must name this exact draft snapshot.
  const result = runPreview.data ?? runPreview.variables?.previous
  const preview = result?.document === doc ? result : undefined

  const save = useMutation({
    mutationFn: ({ draft }: { draft: Draft; count: number }) => apiFetch<RegistryLifecycleSettings>(`/project/${pid}/registry/lifecycle${target.search}`, {
      method: "PUT", cloud: target.cloud, body: { document: draft.document, revision: draft.revision },
    }),
    onSuccess: (next, { count }) => {
      setSaved(count)
      setDraft(undefined)
      runPreview.reset()
      toast.success("Life cycle saved")
      qc.setQueryData(["registry", pid, "lifecycle", ...target.key], { ...next, historySince: state?.historySince, lastRun: state?.lastRun })
      void qc.invalidateQueries({ queryKey: ["registry", pid, "lifecycle"] })
    },
  })

  if (lifecycle.error && !state) return <LoadError subject="life cycle" error={lifecycle.error} retry={() => void lifecycle.refetch()} />
  if (!state || !doc) return <p role="status" className="flex items-center gap-2 text-sm text-muted-foreground">Loading life cycle…</p>
  const conflict = save.error instanceof ApiError && save.error.status === 409
  const policies = doc.policies ?? []
  const setPolicies = (next: RegistryLifecyclePolicy[], mirrors = doc.mirrors) => {
    setSaved(null)
    runPreview.reset()
    if (!conflict) save.reset()
    setDraft((old) => ({
      document: { ...(old?.document ?? state.document), mirrors, policies: next.length ? next : undefined },
      original: old?.original ?? state.document,
      revision: old?.revision ?? state.revision,
    }))
  }
  const updatePolicy = (index: number, policy: RegistryLifecyclePolicy) => setPolicies(policies.map((p, i) => (i === index ? policy : p)))
  const addPolicy = () => {
    const fallback = policies.findIndex((p) => p.repositories === "*")
    const policy = fallback < 0 ? { protect: ["latest", "v*"], rules: [{ tags: "*", olderThanDays: 30 }] } : structuredClone(policies[fallback])
    setPolicies(policies.toSpliced(fallback < 0 ? policies.length : fallback, 0, { ...policy, repositories: policies.length === 0 ? "*" : "" }))
  }
  const movePolicy = (from: number, to: number) => {
    const next = [...policies]
    ;[next[from], next[to]] = [next[to], next[from]]
    setPolicies(next)
  }
  const dirty = !!draft && JSON.stringify(doc) !== JSON.stringify(draft.original)
  const mirrorPolicies = Object.entries(doc.mirrors ?? {}).map(([host, policy]) => ({ host, policy: { ...policy, repositories: "*" } }))
  const invalid = [...policies, ...mirrorPolicies.map((p) => p.policy)].map(policyProblem).find(Boolean)
  const canSave = canManage && dirty && !!preview && !invalid && !save.isPending && !conflict
  const failure = conflict
    ? "Someone else changed the life cycle rules. Copy any edits you want to keep, reload this page, then reapply your changes and preview again before saving."
    : (save.error ?? runPreview.error)?.message

  return (
    <div className="grid min-w-0 grid-cols-1 gap-6">
      <div className="space-y-2">
        <h2 className="text-lg font-semibold">Life cycle</h2>
        <p className="text-sm text-muted-foreground">
          Own images keep every tag until you set a policy. A rule removes your tags only: it never deletes an image, and the
          registry still removes an image without a tag once its push is more than 7 days old. Space comes back within about an
          hour; for images pushed in the last 7 days, when they are 7 days old. No credit is promised. A changed policy deletes
          nothing in its first hour; Off works at once.
        </p>
      </div>

      <dl className="grid gap-3 border bg-card p-4 text-sm sm:grid-cols-3">
        <div>
          <dt className="text-eyebrow">Next run</dt>
          <dd>{state.nextRunAt ? fmtDateTime(state.nextRunAt) : "Not scheduled"}</dd>
        </div>
        {state.historySince && (
          <div>
            <dt className="text-eyebrow">Pull history since</dt>
            <dd>{fmtDateTime(state.historySince)}</dd>
          </div>
        )}
        <div>
          <dt className="text-eyebrow">Last run</dt>
          <dd>{state.lastRun ? runText(state.lastRun) : "None yet"}</dd>
        </div>
      </dl>

      {!canManage && (
        <p className="text-sm text-muted-foreground">You can read these policies and run a preview. Saving a change needs the project cloud resource management permission.</p>
      )}

      <section className="space-y-3" aria-label="Policies">
        <h3 className="font-semibold">Policies</h3>
        {mirrorPolicies.map(({ host, policy }) => (
          <PolicyEditor key={host} mirror title={`Mirror: ${host}`} policy={policy} readOnly={!canManage || save.isPending}
            onChange={({ protect, rules }) => setPolicies(policies, { ...doc.mirrors, [host]: { protect, rules } })}
            onRemove={() => setPolicies(policies, { ...doc.mirrors, [host]: {} })} />
        ))}
        {policies.map((policy, index) => {
          const title = policy.repositories === "*" ? "Default policy" : `Policy for ${policy.repositories || "a repository"}`
          return (
            <PolicyEditor
              key={index} title={title} policy={policy} readOnly={!canManage || save.isPending}
              onChange={(p) => updatePolicy(index, p)}
              onRemove={() => setPolicies(policies.filter((_, i) => i !== index))}
              onMoveUp={index > 0 ? () => movePolicy(index, index - 1) : undefined}
              onMoveDown={index < policies.length - 1 ? () => movePolicy(index, index + 1) : undefined}
            />
          )
        })}
        {canManage && policies.length < 20 && (
          <Button type="button" variant="outline" size="sm" onClick={addPolicy} disabled={save.isPending}>
            <Plus aria-hidden="true" /> Add policy
          </Button>
        )}
      </section>

      <section className="space-y-3" aria-label="Preview and save">
        <div className="flex items-center gap-2 max-sm:flex-wrap">
          <Button
            type="button" variant="outline" disabled={runPreview.isPending || save.isPending || !!invalid}
            onClick={() => runPreview.mutate({ document: doc })}
          >
            {runPreview.isPending && !preview ? "Checking…" : "Preview"}
          </Button>
          <Button type="button" disabled={!canSave} onClick={() => { if (canSave && draft && preview) save.mutate({ draft, count: preview.total }) }}>
            {save.isPending ? "Saving…" : "Save"}
          </Button>
          {!preview && <p className="text-sm text-muted-foreground">Preview before Save: see which tags would go now.</p>}
        </div>
        {!preview && invalid && !dirty && <p className="text-sm text-destructive-text">{invalid}</p>}
        {dirty && invalid && <p role="alert" className="text-sm text-destructive-text">{invalid}</p>}
        {failure && (
          <Alert variant="destructive">
            <TriangleAlert aria-hidden="true" />
            <AlertDescription>{failure}</AlertDescription>
          </Alert>
        )}
        {saved !== null && (
          <p role="status" className="text-sm">Life cycle saved. The preview found {plural(saved, "tag")} that would go at the time. These rules delete nothing in the first hour after a change. A later run can still keep tags, for example if they change or a pull makes them ineligible.</p>
        )}
      </section>

      {preview && (
        <section className="space-y-3 border bg-card p-4" aria-label="Preview">
          <h3 className="font-semibold">Preview: {plural(preview.total, "tag")} would go now</h3>
          {preview.lines.length === 0 ? (
            <p className="text-sm text-muted-foreground">No tag would be removed now.</p>
          ) : (
            <ul aria-label="Tags that would go" className="divide-y">
              {preview.lines.map((r, i) => (
                <li key={`${r.repository}:${r.tag}:${i}`} className="py-2 text-sm">
                  <p className="font-mono wrap-anywhere">{r.repository}:{r.tag}</p>
                  <p className="text-xs text-muted-foreground">
                    {r.mirrorId ? `Mirror ${r.mirrorId}` : `Policy ${r.policy}`}, rule {r.rule} · {r.firstSeen ? "first seen" : "pushed"} {fmtDateTime(r.pushedAt)} · last pulled{" "}
                    {r.lastPulledAt ? fmtDateTime(r.lastPulledAt) : "no pull recorded"}
                  </p>
                  {r.subject && <p className="text-xs text-muted-foreground wrap-anywhere">Signature for {r.subject}</p>}
                  <p className="text-xs text-muted-foreground wrap-anywhere">Digest {r.digest}</p>
                </li>
              ))}
            </ul>
          )}
          {preview.next !== undefined && (
            <Button type="button" variant="outline" size="sm" disabled={runPreview.isPending || save.isPending} onClick={() => runPreview.mutate({ document: doc, previous: preview })}>
              {runPreview.isPending ? "Loading…" : "Show more"}
            </Button>
          )}
          <dl className="grid gap-3 text-sm sm:grid-cols-2">
            <div>
              <dt className="text-eyebrow">Kept</dt>
              <dd>{countText(preview.kept)}</dd>
            </div>
            <div>
              <dt className="text-eyebrow">Held by the platform</dt>
              <dd>{countText(preview.held)}</dd>
            </div>
          </dl>
        </section>
      )}

      <Runs pid={pid} target={target} />
    </div>
  )
}
