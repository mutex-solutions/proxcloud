import { useMemo, useState } from "react"
import { Download } from "lucide-react"
import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"
import { diffFiles, diffPage, visibleText, type DiffFile } from "./diff"
import type { CodingChange, CodingWarning } from "./useCoding"

function warningText(code: string) {
  switch (code) {
    case "credential": return "This added line looks like a credential."
    case "hidden": return "This text contains invisible characters. Look for the U+ marks."
    case "workflow": return "The portal cannot publish workflow files. Download the patch instead."
    case "more": return "There are more warnings than can be listed. Check the rest of the change too."
    default: return `Review this warning (${visibleText(code)}).`
  }
}

function downloadPatch(patch: string) {
  const href = URL.createObjectURL(new Blob([patch], { type: "text/plain;charset=utf-8" }))
  const link = document.createElement("a")
  link.href = href
  link.download = "change.patch"
  link.click()
  setTimeout(() => URL.revokeObjectURL(href), 1000)
}

type FileSummary = CodingChange["files"][number]

export function ChangeView({ change, unfinished }: { change: CodingChange; unfinished: boolean }) {
  const files = useMemo(() => diffFiles(change.patch), [change.patch])
  return (
    <>
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="text-sm text-muted-foreground">Change from turn {change.turn} · {change.files.length} {change.files.length === 1 ? "file" : "files"}</p>
        <Button variant="outline" size="sm" onClick={() => downloadPatch(change.patch)}><Download aria-hidden="true" /> Download patch</Button>
      </div>
      {unfinished && <p className="text-sm">The agent did not finish. Read the change with care.</p>}
      {change.warnings.length > 0 && (
        <div className="grid gap-2 rounded-md border bg-muted/30 p-3 text-sm">
          <h3 className="font-semibold">Warnings</h3>
          <ul className="grid list-disc gap-1 pl-5 wrap-anywhere">
            {change.warnings.map((w, i) => (
              <li key={i}>{w.path && <><code>{visibleText(w.path)}{w.line > 0 ? `:${w.line}` : ""}</code>{" — "}</>}{warningText(w.code)}</li>
            ))}
          </ul>
        </div>
      )}
      {change.files.length === 0 && <p className="text-sm">No files changed.</p>}
      {change.files.map((file, i) => (
        <FileChange key={file.path} file={file} patch={change.patch} range={files[i]} warnings={change.warnings.filter((w) => w.path === file.path)} />
      ))}
    </>
  )
}

function FileChange({ file, patch, range, warnings }: { file: FileSummary; patch: string; range?: DiffFile; warnings: CodingWarning[] }) {
  const [open, setOpen] = useState(false)
  return (
    <details className="min-w-0 rounded-md border" onToggle={(e) => setOpen(e.currentTarget.open)}>
      <summary className="cursor-pointer rounded-md bg-muted/30 px-3 py-2 text-sm focus-visible:outline-2 focus-visible:outline-ring">
        <code className="break-all">{visibleText(file.path)}</code>{" "}
        <span className="text-muted-foreground">{file.status} </span>
        <span className="whitespace-nowrap" aria-label={`${file.added} added, ${file.deleted} deleted`}>+{file.added} −{file.deleted}</span>
      </summary>
      {open && <div className="grid min-w-0 gap-2 border-t">
        {warnings.filter((w) => !w.line).map((w) => <p key={w.code} className="px-3 pt-2 text-sm">{warningText(w.code)}</p>)}
        {range ? <DiffLines path={file.path} patch={patch} range={range} warnings={warnings} /> : <p className="p-3 text-sm">File preview is unavailable. Download the patch to read it.</p>}
      </div>}
    </details>
  )
}

function DiffLines({ path, patch, range, warnings }: { path: string; patch: string; range: DiffFile; warnings: CodingWarning[] }) {
  const [pages, setPages] = useState<Parameters<typeof diffPage>[2][]>([undefined])
  const [index, setIndex] = useState(0)
  const { rows, nextPage } = diffPage(patch, range, pages[index])
  return (
    <>
      <div role="region" aria-label={`Diff lines for ${visibleText(path)}`} tabIndex={0} dir="ltr" className="overflow-x-auto p-1 font-mono text-xs focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-ring">
        <div className="grid w-max min-w-full">
          {rows.map((r, i) => (
            <div key={i} className={cn("grid grid-cols-[5em_5em_1.5em_auto] leading-6", r.sign === "+" && "bg-emerald-100 text-emerald-950 dark:bg-emerald-950 dark:text-emerald-100", r.sign === "-" && "bg-red-100 text-red-950 dark:bg-red-950 dark:text-red-100")}>
              <span className="pr-2 text-right">{r.old}</span><span className="pr-2 text-right">{r.next}</span><span>{r.sign}</span>
              <code className="whitespace-pre pr-2">{visibleText(r.text)}</code>
              {r.sign === "+" && warnings.filter((w) => w.line === r.next).map((w) => (
                <span key={w.code} className="col-start-4 text-xs font-semibold">{warningText(w.code)}</span>
              ))}
            </div>
          ))}
        </div>
      </div>
      {(index > 0 || nextPage) && (
        <div className="flex flex-wrap items-center gap-2 px-2 pb-2">
          <Button size="sm" variant="outline" disabled={index === 0} onClick={() => setIndex(index - 1)}>Previous lines</Button>
          <span role="status" className="text-sm text-muted-foreground">Part {index + 1}</span>
          <Button size="sm" variant="outline" disabled={!nextPage} onClick={() => {
            if (!pages[index + 1]) setPages([...pages, nextPage])
            setIndex(index + 1)
          }}>Next lines</Button>
        </div>
      )}
    </>
  )
}
