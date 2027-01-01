// Key/value details the way a detail page lists them: a fixed, muted label column with the value
// right next to it, left-aligned, so a row is read in one look instead of across half the page.
// Technical values (addresses, MACs, ids) are monospace and can carry a copy button.
import { useEffect, useRef, useState, type ReactNode } from "react"
import { Check, Copy } from "lucide-react"
import { toast } from "sonner"
import { cn } from "@/lib/utils"

export function DetailList({ children, className }: { children: ReactNode; className?: string }) {
  return <dl className={cn("grid text-sm", className)}>{children}</dl>
}

export function DetailItem({
  label,
  children,
  mono,
  copy,
  className,
}: {
  label: string
  children: ReactNode
  /** A technical value: an address, a MAC, an id. */
  mono?: boolean
  /** The text a copy button puts on the clipboard. No button without it. */
  copy?: string
  className?: string
}) {
  return (
    <div
      className={cn(
        "grid gap-x-4 gap-y-0.5 border-b border-border py-2.5 first:pt-0 last:border-0 last:pb-0",
        "sm:grid-cols-[160px_minmax(0,1fr)] sm:items-start",
        className,
      )}
    >
      <dt className="text-muted-foreground sm:leading-6">{label}</dt>
      <dd className={cn("flex min-h-6 min-w-0 items-center gap-1.5", mono && "font-mono text-[0.8125rem]")}>
        <span className="min-w-0 break-words">{children}</span>
        {copy ? <CopyButton value={copy} label={label} /> : null}
      </dd>
    </div>
  )
}

// A quiet icon button that copies `value`. It answers in place (a tick for a moment) and, where the
// browser has no clipboard (plain http) or refuses, shows the value so it can be selected by hand.
// secret: the message of a failure then leaves the value out.
export function CopyButton({ value, label, className, secret }: { value: string; label: string; className?: string; secret?: boolean }) {
  const [copied, setCopied] = useState(false)
  const timer = useRef<number | undefined>(undefined)
  useEffect(() => () => window.clearTimeout(timer.current), [])
  return (
    <button
      type="button"
      aria-label={`Copy ${label}`}
      title={`Copy ${label}`}
      className={cn(
        "inline-flex size-6 shrink-0 items-center justify-center text-muted-foreground transition-colors",
        "hover:bg-accent hover:text-foreground focus-visible:outline-none focus-visible:ring-[3px] focus-visible:ring-ring",
        className,
      )}
      onClick={async (e) => {
        e.stopPropagation()
        try {
          await navigator.clipboard.writeText(value)
          setCopied(true)
          window.clearTimeout(timer.current)
          timer.current = window.setTimeout(() => setCopied(false), 1500)
        } catch {
          toast.error(secret ? "Couldn't copy. Select it on the page and copy it." : `Couldn't copy. Select and copy it: ${value}`, { duration: 30000 })
        }
      }}
    >
      {copied ? <Check className="size-3.5 text-success" aria-hidden="true" /> : <Copy className="size-3.5" aria-hidden="true" />}
      <span className="sr-only" aria-live="polite">{copied ? "Copied" : ""}</span>
    </button>
  )
}
