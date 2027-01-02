// The ordered rules of one HTTP or HTTPS listener: a list, and a dialog for one rule. The page that holds the listener saves.
import { useId, useState, type ReactNode } from "react"
import { Plus, Trash2 } from "lucide-react"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import {
  ANSWERS, MAX_RULES, actionText, conditionOf, conditionText, draftOf, ruleOf, ruleProblems,
  type HTTPRule, type RuleDraft, type RuleTarget,
} from "./httpRules"

export type { HTTPRule }

// pools: the names of the HTTP pools. hasHTTPS: the load balancer has an HTTPS listener on port 443.
// mode "clear" only takes rules away, one by one. onDialog: the dialog of a rule opens or closes, for a page that keeps
// the listener as it is meanwhile.
export function LBHTTPRules({ rules, pools, protocol, hasHTTPS, mode, onChange, onDialog }: RuleTarget & {
  rules: HTTPRule[]
  mode: "edit" | "clear" | "view"
  onChange: (next: HTTPRule[]) => void
  onDialog?: (open: boolean) => void
}) {
  const [open, setOpenRule] = useState<{ rule?: HTTPRule } | null>(null) // no rule: a new one
  const setOpen = (next: typeof open) => { setOpenRule(next); onDialog?.(!!next) }
  const editing = mode === "edit"
  if ((protocol !== "http" && protocol !== "https") || (!editing && !rules.length)) return null
  const target = { pools, protocol, hasHTTPS }
  const swap = (i: number, j: number) => onChange(rules.map((r, k) => (k === i ? rules[j] : k === j ? rules[i] : r)))
  // The list can be read again behind the dialog: a rule that is no longer in it is not written over another one.
  const at = open?.rule ? rules.indexOf(open.rule) : rules.length
  const blocked = at < 0 ? "This rule was changed or removed meanwhile. Cancel and open it again."
    : at >= MAX_RULES ? `A listener takes at most ${MAX_RULES} rules.` : undefined
  return (
    <section className="grid basis-full gap-2 text-sm" aria-label="Routing rules">
      <p className="text-xs text-muted-foreground">
        Rules are tried from top to bottom and the first match decides, also when its pool has no server up. A request that
        matches no rule goes to the listener's own pool. The query string is ignored. Rules route requests, they are not access control.
      </p>
      {protocol === "http" && (
        <p className="text-xs text-muted-foreground">
          Adding the first rule overwrites X-Forwarded-Proto with http for every forwarded request, including requests to the default pool.
          If a proxy ends TLS, connect it to an HTTPS listener so your servers see https.
        </p>
      )}
      {rules.length > 0 && (
        <ol className="grid gap-2">
          {rules.map((r, i) => {
            const problems = mode === "view" ? [] : Object.values(ruleProblems(draftOf(r), rules.filter((_, j) => j !== i), target))
            return (
              <li key={conditionOf(r)} className="flex flex-wrap items-center gap-2 border px-2 py-1">
                <span className="text-muted-foreground">{i + 1}.</span>
                <span className="min-w-0 flex-1 basis-[calc(100%-2rem)] wrap-anywhere sm:basis-0">If {conditionText(r)}: {actionText(r)}</span>
                {editing && <>
                  <Button type="button" variant="ghost" size="sm" disabled={i === 0} aria-label={`Move rule ${i + 1} up`} onClick={() => swap(i, i - 1)}>Up</Button>
                  <Button type="button" variant="ghost" size="sm" disabled={i === rules.length - 1} aria-label={`Move rule ${i + 1} down`} onClick={() => swap(i, i + 1)}>Down</Button>
                  <Button type="button" variant="ghost" size="sm" aria-label={`Edit rule ${i + 1}`} onClick={() => setOpen({ rule: r })}>Edit</Button>
                </>}
                {mode !== "view" && (
                  <Button type="button" variant="ghost" size="sm" aria-label={`Remove rule ${i + 1}`} onClick={() => onChange(rules.filter((_, j) => j !== i))}>
                    <Trash2 aria-hidden="true" /> Remove
                  </Button>
                )}
                {problems.length > 0 && <p className="basis-full text-xs text-destructive">{problems.join(" ")}</p>}
              </li>
            )
          })}
        </ol>
      )}
      {editing && (
        <div className="flex flex-wrap items-center gap-2">
          <Button type="button" variant="outline" size="sm" disabled={rules.length >= MAX_RULES} onClick={() => setOpen({})}>
            <Plus aria-hidden="true" /> Add rule
          </Button>
          {rules.length >= MAX_RULES && <span className="text-xs text-muted-foreground">A listener takes at most {MAX_RULES} rules.</span>}
        </div>
      )}
      {editing && open && (
        <Dialog open onOpenChange={(v) => { if (!v) setOpen(null) }}>
          <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto">
            <DialogHeader>
              <DialogTitle>{open.rule ? "Edit rule" : "Add rule"}</DialogTitle>
              <DialogDescription>A request matches when every condition given is met. A new rule goes to the end of the list.</DialogDescription>
            </DialogHeader>
            <HTTPRuleForm rule={open.rule} others={rules.filter((r) => r !== open.rule)} {...target} blocked={blocked}
              onCancel={() => setOpen(null)}
              onDone={(next) => {
                onChange(open.rule ? rules.map((r, k) => (k === at ? next : r)) : [...rules, next])
                setOpen(null)
              }} />
          </DialogContent>
        </Dialog>
      )}
    </section>
  )
}

// One rule in the dialog. What is typed stays here until it is right and confirmed.
export function HTTPRuleForm({ rule, others, blocked, onCancel, onDone, ...target }: RuleTarget & {
  rule?: HTTPRule
  others: HTTPRule[]
  blocked?: string
  onCancel: () => void
  onDone: (next: HTTPRule) => void
}) {
  const id = useId()
  const [draft, setDraft] = useState<RuleDraft>(() => draftOf(rule))
  const [tried, setTried] = useState(!!rule) // a new rule shows what is missing once it was sent
  const set = (patch: Partial<RuleDraft>) => setDraft((d) => ({ ...d, ...patch }))
  const problems = ruleProblems(draft, others, target)
  const shown = tried ? problems : {}
  const redirects = target.protocol === "http" && target.hasHTTPS
  // The label, the control and the error of one field, tied together for a screen reader.
  const field = (name: keyof typeof problems, label: string, control: (props: { id: string; "aria-invalid"?: true; "aria-describedby"?: string }) => ReactNode, help?: string) => (
    <div className="grid gap-2">
      <Label htmlFor={`${id}-${name}`}>{label}</Label>
      {control({
        id: `${id}-${name}`,
        "aria-invalid": shown[name] ? true : undefined,
        "aria-describedby": [shown[name] && `${id}-${name}-error`, help && `${id}-${name}-help`].filter(Boolean).join(" ") || undefined,
      })}
      {shown[name] && <p id={`${id}-${name}-error`} role="alert" className="text-xs text-destructive">{shown[name]}</p>}
      {help && <p id={`${id}-${name}-help`} className="text-xs text-muted-foreground">{help}</p>}
    </div>
  )
  return (
    <form className="grid gap-4" noValidate onSubmit={(e) => {
      e.preventDefault()
      setTried(true)
      if (blocked || Object.keys(problems).length) return
      const next = ruleOf(draft)
      if (rule && JSON.stringify(next) === JSON.stringify(ruleOf(draftOf(rule)))) onCancel() // nothing was changed
      else onDone(next)
    }}>
      {field("host", "Host", (p) => (
        <Input {...p} autoComplete="off" spellCheck={false} placeholder="shop.example.org" value={draft.host} onChange={(e) => set({ host: e.target.value })} />
      ), "One exact name. Empty matches every host.")}
      <div className="grid gap-2">
        <Label htmlFor={`${id}-match`}>Path condition</Label>
        <Select value={draft.match} onValueChange={(v) => set({ match: v as RuleDraft["match"] })}>
          <SelectTrigger id={`${id}-match`} className="w-full"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value="any">Any path</SelectItem>
            <SelectItem value="exact">Exact path</SelectItem>
            <SelectItem value="prefix">Path and everything below it</SelectItem>
          </SelectContent>
        </Select>
      </div>
      {draft.match !== "any" && field("path", "Path", (p) => (
        <Input {...p} className="font-mono" autoComplete="off" spellCheck={false} placeholder="/api" value={draft.path} onChange={(e) => set({ path: e.target.value })} />
      ), draft.match === "prefix" ? "Whole parts only: /api matches /api and /api/1, not /apix. Upper and lower case differ, and the query is ignored."
        : "This path only, not what is below it. Upper and lower case differ, and the query is ignored.")}
      {field("action", "Action", (p) => (
        <Select value={draft.action} onValueChange={(v) => set({ action: v as HTTPRule["action"] })}>
          <SelectTrigger {...p} className="w-full"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value="forward">Forward to a pool</SelectItem>
            {(redirects || draft.action === "redirect_https") && <SelectItem value="redirect_https">Redirect to HTTPS</SelectItem>}
            <SelectItem value="fixed">Fixed answer</SelectItem>
          </SelectContent>
        </Select>
      ), draft.action === "redirect_https" ? "Answers 308 and leads to the host above over HTTPS, with the same path and query."
        : target.protocol === "http" && !redirects ? "A redirect to HTTPS needs an HTTPS listener on port 443." : undefined)}
      {draft.action === "forward" && field("pool", "Pool", (p) => (
        <Select value={draft.pool} onValueChange={(v) => set({ pool: v })}>
          <SelectTrigger {...p} className="w-full"><SelectValue placeholder="Choose a pool" /></SelectTrigger>
          <SelectContent>{target.pools.map((name) => <SelectItem key={name} value={name}>{name}</SelectItem>)}</SelectContent>
        </Select>
      ))}
      {draft.action === "fixed" && field("status", "Answer", (p) => (
        <Select value={String(draft.status)} onValueChange={(v) => set({ status: Number(v) })}>
          <SelectTrigger {...p} className="w-full"><SelectValue /></SelectTrigger>
          <SelectContent>{Object.entries(ANSWERS).map(([status, text]) => <SelectItem key={status} value={status}>{status} {text}</SelectItem>)}</SelectContent>
        </Select>
      ))}
      {blocked && <p role="alert" className="text-xs text-destructive">{blocked}</p>}
      <DialogFooter>
        <Button type="button" variant="outline" onClick={onCancel}>Cancel</Button>
        <Button type="submit" disabled={!!blocked}>{rule ? "Change rule" : "Add rule"}</Button>
      </DialogFooter>
    </form>
  )
}
