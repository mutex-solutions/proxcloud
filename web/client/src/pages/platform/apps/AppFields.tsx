// The fields of an app's form, for the install and for the settings. Their texts come from the app and are shown as text.
import type { ReactNode } from "react"
import { Checkbox } from "@/components/ui/checkbox"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { FIELD, type AppProblem, type ShownField } from "./apps"

// A control with its label, its help and what is wrong with it, tied together for a screen reader.
export function Field({ id, label, optional, help, problem, children }: {
  id: string; label: string; optional?: boolean; help?: ReactNode; problem?: string
  children: (props: { id: string; "aria-invalid"?: true; "aria-describedby"?: string }) => ReactNode
}) {
  const describedBy = [help && `${id}-help`, problem && `${id}-problem`].filter(Boolean).join(" ")
  return (
    <div className="grid min-w-0 gap-2">
      <Label htmlFor={id}>{label}{optional && <span className="font-normal text-muted-foreground">(optional)</span>}</Label>
      {children({ id, "aria-invalid": problem ? true : undefined, "aria-describedby": describedBy || undefined })}
      {help && <p id={`${id}-help`} className="text-xs text-muted-foreground wrap-anywhere">{help}</p>}
      {problem && <p id={`${id}-problem`} className="text-xs text-destructive-text">{problem}</p>}
    </div>
  )
}

export function AppFields({ fields, problems, installed, onChange, onChoice }: {
  fields: ShownField[]
  problems: AppProblem[]
  installed?: boolean // the app is there: a fixed field cannot be changed, and a secret that is left empty stays
  onChange: (key: string, value: unknown) => void
  onChoice?: () => void // after a control that has nothing to leave: a choice or a box
}) {
  return fields.map((f) => {
    const id = FIELD + f.key
    const problem = problems.find((p) => p.field === f.key)?.message
    const disabled = installed && f.fixed
    if (f.type === "note") {
      return (
        <div key={f.key} className="border-l-2 border-border-strong pl-3 text-sm wrap-anywhere">
          <p>{f.label}</p>
          {f.help && <p className="text-muted-foreground">{f.help}</p>}
        </div>
      )
    }
    if (f.type === "boolean") {
      return (
        <div key={f.key} className="grid gap-1">
          <div className="flex items-center gap-2">
            <Checkbox id={id} checked={String(f.value) === "true"} disabled={disabled} aria-invalid={!!problem}
              aria-describedby={`${id}-help`} onCheckedChange={(v) => { onChange(f.key, v === true); onChoice?.() }} />
            <Label htmlFor={id}>{f.label}</Label>
          </div>
          <p id={`${id}-help`} className="text-xs text-muted-foreground">{f.help}{problem && <span className="block text-destructive-text">{problem}</span>}</p>
        </div>
      )
    }
    const secret = f.type === "secret"
    const help = [f.help, disabled ? "This cannot be changed after the install." : installed && secret ? "Leave it empty to keep the one that is stored." : ""]
      .filter(Boolean).join(" ")
    return (
      <Field key={f.key} id={id} label={f.label} optional={!f.required} help={help} problem={problem}>
        {(props) => f.type === "choice" ? (
          <Select value={String(f.value)} disabled={disabled} onValueChange={(v) => { onChange(f.key, v); onChoice?.() }}>
            <SelectTrigger {...props} className="w-full"><SelectValue placeholder="Choose one" /></SelectTrigger>
            <SelectContent>{f.options?.map((o) => <SelectItem key={o} value={o}>{o}</SelectItem>)}</SelectContent>
          </Select>
        ) : (
          <Input {...props} type={secret ? "password" : "text"} value={String(f.value)} disabled={disabled} aria-required={f.required || undefined}
            // new-password: a browser neither fills in a saved password nor offers the user's own.
            autoComplete={secret ? "new-password" : "off"} spellCheck={false} autoCapitalize="none"
            inputMode={f.type === "number" ? "decimal" : f.type === "email" ? "email" : undefined}
            placeholder={f.default && f.preset === undefined ? "Filled in by the platform" : undefined}
            onChange={(e) => onChange(f.key, e.target.value)} />
        )}
      </Field>
    )
  })
}

// Everything that is wrong, above a form that was refused. A line goes to its field.
export function ProblemSummary({ title, problems, labels }: { title: string; problems: AppProblem[]; labels: Record<string, string> }) {
  return (
    <div role="alert" className="border border-destructive/40 bg-destructive/10 p-3 text-sm">
      <p className="font-medium">{title}</p>
      <ul className="mt-1 list-disc pl-5">
        {problems.map((p) => {
          const text = `${labels[p.field] ? `${labels[p.field]}: ` : ""}${p.message}`
          const field = () => document.getElementById(FIELD + p.field) ?? document.getElementById(`app-${p.field}`)
          return (
            <li key={`${p.field} ${p.message}`}>
              {labels[p.field] ? <button type="button" className="text-left underline underline-offset-4" onClick={() => field()?.focus()}>{text}</button> : text}
            </li>
          )
        })}
      </ul>
    </div>
  )
}
