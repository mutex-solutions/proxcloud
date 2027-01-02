// metalCommon.tsx: the components that the tabs of the physical servers page share.
import { useRef } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { apiFetch, type ReqOpts } from "@/lib/api"
import { ErrorNote } from "@/pages/setup/common"
import { base, type Fact, type Step } from "./metalApi"

export function StepDialog({ step, close }: { step: Step; close: () => void }) {
  const qc = useQueryClient()
  // The request can hold a password. As a variable of the mutation it would stay there for as long as a refusal is shown.
  const request = useRef<(ReqOpts & { path: string }) | null>(null)
  const save = useMutation({
    mutationFn: () => {
      const { path, ...opts } = request.current!
      request.current = null
      return apiFetch(base + path, { method: "POST", ...opts })
    },
    onSuccess: () => {
      toast.success("Request accepted")
      close()
    },
    onSettled: () => qc.invalidateQueries({ queryKey: ["metal"] }),
  })
  return (
    <Dialog open onOpenChange={(o) => !o && !save.isPending && close()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{step.title}</DialogTitle>
          <DialogDescription>{step.text}</DialogDescription>
        </DialogHeader>
        <form className="grid min-w-0 gap-4 text-sm" onSubmit={(e) => {
          e.preventDefault()
          const form = new FormData(e.currentTarget)
          // A password can begin or end with a space.
          request.current = step.request((name) => { const v = String(form.get(name) ?? ""); return name.endsWith("password") ? v : v.trim() })
          for (const input of e.currentTarget.querySelectorAll<HTMLInputElement>("input[type=password]")) input.value = ""
          save.mutate()
        }}>
          {step.fields}
          <ErrorNote title="Not done" error={save.error} />
          <DialogFooter>
            <Button type="button" variant="outline" disabled={save.isPending} onClick={close}>Cancel</Button>
            <Button type="submit" variant={step.danger ? "destructive" : "default"} disabled={save.isPending}>{step.action}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}

export const Facts = ({ rows }: { rows: Fact[] }) => (
  <dl className="grid gap-x-6 gap-y-2 text-sm sm:grid-cols-[max-content_1fr]">
    {rows.map(([name, value]) => (
      <div key={name} className="contents"><dt className="text-muted-foreground">{name}</dt><dd className="min-w-0 break-words">{value}</dd></div>
    ))}
  </dl>
)
