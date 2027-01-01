// The dialog of every change of an installed app that asks for something: its settings, an update, and a run that needs a
// one-time secret again. The API checks the values and says what is wrong at which field.
import { useState } from "react"
import { useMutation } from "@tanstack/react-query"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Label } from "@/components/ui/label"
import { AppFields, ProblemSummary } from "./AppFields"
import { formValues, problemsOf, shownFields, type App, type AppField } from "./apps"

export type AppChange = { action: "RETRY" | "SET_VALUES" | "UPDATE"; data: Record<string, unknown> }

export function AppChangeDialog({ action, title, text, app, form: fullForm, nameField = "", version, once, cloudEnding, send, onClose }: {
  action: AppChange["action"]; title: string; text: string; app: App
  form: AppField[] // of the version the change leads to
  nameField?: string // the field that a name of this cloud takes the place of
  version?: string // the one an UPDATE goes to
  once: string[] // the one-time secrets a RETRY needs
  cloudEnding: string
  send: (change: AppChange) => Promise<unknown>
  onClose: () => void
}) {
  const [typed, setTyped] = useState<Record<string, unknown>>(action === "RETRY" ? {} : app.values ?? {})
  const [cloudName, setCloudName] = useState(!!app.cloudName)
  const change = useMutation({
    mutationFn: () => send({ action, data: body() }),
    gcTime: 0, // the values can hold a password
    onSuccess: onClose,
  })
  const problems = problemsOf(change.error)
  const settings = action === "SET_VALUES"
  const form: AppField[] = action === "RETRY"
    ? once.map((key) => {
      const field = fullForm.find((f) => f.key === key) ?? { key, type: "secret" as const, label: key, required: true }
      return { ...field, required: field.required && !app.installed, showIf: undefined } // an app that was installed can do without
    })
    // An update asks for nothing, unless the new version does not take the values of the old one.
    : settings || problems.length ? fullForm : []
  const ownName = !(settings && cloudName)
  // Fields that are read from others keep their place in shownFields, so the name is taken out after it.
  const fields = shownFields(form, typed).filter((f) => (action === "RETRY" || !(settings && f.once)) && (ownName || f.key !== nameField))
  const body = () => {
    const values = formValues(fields, typed)
    if (action === "RETRY") return { values }
    if (action === "UPDATE") return { version, ...(fields.length ? { values } : {}) }
    if (cloudName === !!app.cloudName) return { values: cloudName ? { ...values, [nameField]: app.cloudName } : values }
    return { values, cloudName }
  }
  const labels = Object.fromEntries(fields.map((f) => [f.key, f.label]))
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto">
        <form className="grid gap-4" autoComplete="off" noValidate onSubmit={(e) => { e.preventDefault(); change.mutate() }}>
          <DialogHeader>
            <DialogTitle>{title}</DialogTitle>
            <DialogDescription>{text}</DialogDescription>
          </DialogHeader>
          {problems.length ? <ProblemSummary title="This cannot be changed yet" problems={problems} labels={labels} />
            : change.error && <p role="alert" className="text-sm text-destructive-text">{change.error.message}</p>}
          {settings && nameField && (cloudEnding || app.cloudName) && (
            <div className="flex items-center gap-2">
              <Checkbox id="app-cloudName" checked={cloudName} onCheckedChange={(v) => {
                setCloudName(v === true)
                // The name of this cloud is not one the customer can keep.
                if (v !== true && typed[nameField] === app.cloudName) setTyped({ ...typed, [nameField]: "" })
              }} />
              <Label htmlFor="app-cloudName">Use a name of this cloud{app.cloudName && ` (now ${app.cloudName})`}</Label>
            </div>
          )}
          <AppFields fields={fields} problems={problems} installed={action !== "RETRY"} onChange={(key, value) => setTyped((t) => ({ ...t, [key]: value }))} />
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose}>Cancel</Button>
            <Button type="submit" disabled={change.isPending}>{change.isPending ? "Sending…" : settings ? "Save" : title}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
