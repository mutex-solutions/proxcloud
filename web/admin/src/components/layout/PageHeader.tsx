import type { ReactNode } from "react"

// Every page opens the same way, in one compact block: a small context row
// (the breadcrumb on detail pages, else the mono eyebrow — never both, they
// say the same thing), the title in the display face with its description
// under it, the actions centred on that block at the right, and one hard
// full-width rule that starts with the orange marker.
export function PageHeader({
  title,
  description,
  eyebrow,
  breadcrumb,
  actions,
}: {
  title: string
  description?: string
  /** Mono context label above the title (e.g. "Compute"). Not shown when a breadcrumb is given. */
  eyebrow?: string
  /** Breadcrumb node rendered above the title on detail pages. */
  breadcrumb?: ReactNode
  actions?: ReactNode
}) {
  return (
    <header data-slot="page-header" className="mb-6">
      {breadcrumb ? (
        <div className="mb-1.5 font-mono text-muted-foreground [&_[data-slot=breadcrumb-list]]:text-xs">{breadcrumb}</div>
      ) : eyebrow ? (
        <div className="text-eyebrow mb-1.5">{eyebrow}</div>
      ) : null}
      <div className="flex items-center justify-between gap-x-4 gap-y-3 max-sm:flex-wrap">
        <div className="min-w-0">
          <h1 className="font-display text-[1.375rem] leading-7 font-semibold tracking-tight break-words">{title}</h1>
          {description ? <p className="mt-1 text-sm text-muted-foreground">{description}</p> : null}
        </div>
        {actions ? (
          <div className="flex shrink-0 items-center gap-2 max-sm:shrink max-sm:flex-wrap">
            {actions}
          </div>
        ) : null}
      </div>
      <div className="horizon mt-4" />
    </header>
  )
}
