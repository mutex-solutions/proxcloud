const hidden = /[\p{Cc}\p{Cf}\p{Default_Ignorable_Code_Point}\p{Zl}\p{Zp}]/gu

export function visibleText(text: string): string {
  return text.replace(hidden, (c) => c === "\t" || c === "\n" ? c : `⟦U+${c.codePointAt(0)!.toString(16).toUpperCase().padStart(4, "0")}⟧`)
}

export type DiffFile = { start: number; end: number }

// The server has already validated the patch. Its file summaries are in this same order.
// Index offsets rather than splitting up to 4 MiB into strings or one object per line.
export function diffFiles(patch: string): DiffFile[] {
  const files: DiffFile[] = []
  for (const match of patch.matchAll(/(?:^|\n)diff --git /g)) {
    const start = match.index + (match[0][0] === "\n" ? 1 : 0)
    const last = files.at(-1)
    if (last) last.end = start
    files.push({ start, end: patch.length })
  }
  return files
}

type DiffCursor = { offset: number; old: number; next: number; continuation?: number }
type DiffLine = { text: string; old?: number; next?: number; sign?: string }

export function diffPage(patch: string, file: DiffFile, from?: DiffCursor) {
  let { offset, old, next, continuation } = from ?? { offset: patch.indexOf("\n", file.start) + 1, old: 0, next: 0 }
  const rows: DiffLine[] = []
  let chars = 0
  while (offset < file.end && rows.length < 200 && chars < 32_768) {
    const end = continuation ?? patch.indexOf("\n", offset)
    const lineEnd = end < 0 ? file.end : end
    let part = Math.min(lineEnd, offset + 4096)
    // Do not split a Unicode surrogate pair at a display boundary.
    if (part < lineEnd && /[\uDC00-\uDFFF]/u.test(patch[part])) part--
    const text = patch.slice(offset, part)
    let row: DiffLine = { text }
    if (continuation === undefined) {
      const hunk = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(text)
      if (hunk) {
        old = Number(hunk[1])
        next = Number(hunk[2])
      } else if (text[0] === "+" && next) {
        row = { sign: "+", next: next++, text: text.slice(1) }
      } else if (text[0] === "-" && old) {
        row = { sign: "-", old: old++, text: text.slice(1) }
      } else if (text[0] === " " && old && next) {
        row = { old: old++, next: next++, text: text.slice(1) }
      }
    }
    rows.push(row)
    chars += text.length
    continuation = part < lineEnd ? lineEnd : undefined
    offset = continuation === undefined ? lineEnd + 1 : part
  }
  return { rows, nextPage: offset < file.end ? { offset, old, next, continuation } : undefined }
}
