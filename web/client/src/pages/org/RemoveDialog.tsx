import type { ReactNode } from "react"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"

// The confirmation before access, a group or a person in a group is taken away.
export function RemoveDialog({ title, action, pending, onConfirm, close, children }: {
  title: string; action: string; pending: boolean; onConfirm: () => void; close: () => void; children: ReactNode
}) {
  return (
    <Dialog open onOpenChange={(open) => !open && !pending && close()}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription className="wrap-anywhere">{children}</DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button variant="outline" disabled={pending} onClick={close}>Cancel</Button>
          <Button variant="destructive" disabled={pending} onClick={onConfirm}>{pending ? "Removing…" : action}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
