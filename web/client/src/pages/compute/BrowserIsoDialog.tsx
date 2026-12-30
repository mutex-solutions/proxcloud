import { useState, type FormEvent } from "react"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import type { CustomerMedia } from "@/lib/customer-media"
import { browserISODraft } from "@/lib/customer-media-upload"
import { fmtBytes } from "@/lib/format"

export type BrowserISOProgress = { bytes: number; size: number; verifying?: boolean }
export type BrowserISOSelection = { row?: CustomerMedia }

export function BrowserIsoDialog({ selection, busy, maxGiB, progress, onClose, onSubmit, restoreFocus }: {
  selection: BrowserISOSelection; busy: boolean; maxGiB: number; progress?: BrowserISOProgress
  onClose: () => void; restoreFocus: () => void
  onSubmit: (file: File | undefined, draft?: ReturnType<typeof browserISODraft>) => void
}) {
  const [error, setError] = useState<string>()
  const row = selection.row
  const allSent = !!row && row.offset === row.sizeBytes

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy) return
    setError(undefined)
    const fields = new FormData(event.currentTarget)
    const file = fields.get("isoFile")
    if (allSent) { onSubmit(undefined); return }
    if (!(file instanceof File) || !file.size) { setError("Choose an uncompressed ISO file."); return }
    if (row) {
      if (file.size !== row.sizeBytes) { setError("Choose the same unmodified ISO: the file size does not match."); return }
      onSubmit(file)
      return
    }
    try {
      onSubmit(file, browserISODraft({ name: String(fields.get("isoName") ?? ""), sizeBytes: file.size,
        sha256: String(fields.get("sha256") ?? ""), acceptedLicence: fields.get("licence") === "on" }, maxGiB))
    } catch (e) { setError(e instanceof Error ? e.message : "Invalid ISO upload details.") }
  }

  return <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose() }}>
    <DialogContent onCloseAutoFocus={(event) => { event.preventDefault(); restoreFocus() }}>
      <DialogHeader>
        <DialogTitle>{allSent ? "Finish ISO upload" : row ? "Resume ISO upload" : "Upload ISO from device"}</DialogTitle>
        <DialogDescription>{allSent && row ? `All bytes for “${row.name}” are staged. Verify the file and copy it to the provider.`
          : row ? `Select the same unmodified file for “${row.name}”. The upload continues from the last saved byte.`
            : "Use an uncompressed ISO. The project reserves the declared size before the first chunk. An interrupted upload can be resumed for up to 24 hours."}</DialogDescription>
      </DialogHeader>
      <form className="grid gap-4" onSubmit={submit} autoComplete="off">
        {!row && <div className="grid gap-2"><Label htmlFor="upload-iso-name">Name</Label><Input id="upload-iso-name" name="isoName" required disabled={busy} /></div>}
        {!allSent && <div className="grid gap-2"><Label htmlFor="upload-iso-file">ISO file</Label>
          <Input id="upload-iso-file" name="isoFile" type="file" accept=".iso,application/x-iso9660-image" required disabled={busy} /></div>}
        {!row && <>
          <div className="grid gap-2"><Label htmlFor="upload-iso-digest">SHA-256 checksum (optional)</Label>
            <Input id="upload-iso-digest" name="sha256" spellCheck={false} disabled={busy} />
            <p className="text-xs text-muted-foreground">Use the publisher’s digest of the uncompressed file to verify its identity.</p>
          </div>
          <label className="flex items-start gap-2 text-sm"><input name="licence" type="checkbox" required disabled={busy} className="mt-1 accent-primary" />
            I have the right to run this software here.
          </label>
        </>}
        {error && <p role="alert" className="text-sm text-destructive-text">{error}</p>}
        {progress && <div className="grid gap-2 text-sm" role="status">
          <progress aria-label="ISO staging progress" className="w-full accent-primary" max={progress.size} value={progress.bytes} />
          {progress.verifying ? "All bytes staged. Verifying and copying to the provider…" : `${fmtBytes(progress.bytes)} of ${fmtBytes(progress.size)} saved`}
        </div>}
        <DialogFooter>
          <Button type="button" variant="outline" onClick={onClose} disabled={busy}>Cancel</Button>
          <Button type="submit" disabled={busy}>{allSent ? "Verify and copy" : row ? "Resume upload" : "Upload ISO"}</Button>
        </DialogFooter>
      </form>
    </DialogContent>
  </Dialog>
}
