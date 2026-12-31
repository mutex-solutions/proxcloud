import { useState } from "react"
import { toast } from "sonner"
import { MaintenanceAccess } from "@/components/maintenance-access"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import type { ProjectService } from "@/lib/types"

// The allowed source addresses of a database or of a cluster's API. refusal: why they cannot be changed here.
export function CidrsDialog({
  title, help, initial, platformAccess, refusal, onClose, onSubmit,
}: {
  title: string
  help: string
  initial: string[]
  platformAccess?: ProjectService["platform_access"]
  refusal?: string | false
  onClose: () => void
  onSubmit: (allowedCidrs: string[]) => Promise<void>
}) {
  const [cidrs, setCidrs] = useState(initial.join(", "))
  const [pending, setPending] = useState(false)
  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>
            Enter comma-separated CIDRs. {help}
          </DialogDescription>
        </DialogHeader>
        <div className="grid gap-2 py-2">
          <Input
            className="font-mono"
            value={cidrs}
            onChange={(e) => setCidrs(e.target.value)}
            placeholder="192.0.2.0/24, 198.51.100.7/32"
            aria-label={title}
          />
          <MaintenanceAccess access={platformAccess} />
          {refusal && <p role="alert" className="text-xs text-destructive">{refusal}</p>}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>Cancel</Button>
          <Button
            onClick={() => {
              setPending(true)
              onSubmit(cidrs.split(",").map((c) => c.trim()).filter(Boolean))
                .catch((e: Error) => toast.error(e.message))
                .finally(() => setPending(false))
            }}
            disabled={pending || !!refusal}
          >
            {pending ? "Applying…" : "Apply"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
