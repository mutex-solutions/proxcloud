import type { LucideIcon } from "lucide-react"
import { useContext, type ReactNode } from "react"
import { ApiError } from "@/lib/api"
import { LocationContext, locationName } from "@/lib/hooks"
import { Button } from "@/components/ui/button"

import {
  Empty,
  EmptyContent,
  EmptyDescription,
  EmptyHeader,
  EmptyMedia,
  EmptyTitle,
} from "@/components/ui/empty"

export function Elsewhere({ type }: { type: string }) {
  const selection = useContext(LocationContext)
  if (!selection) return null
  const others = selection.choices.filter((p) => p.location !== selection.current.location && p.counts?.[type])
  if (!others.length) return null
  return (
    <div className="flex flex-wrap items-center gap-2 text-sm">
      {type === "TOTAL" && <span>Resources elsewhere:</span>}
      {others.map((p) => (
        <Button key={p.location} variant="link" size="sm" onClick={() => selection.select(p.location)}>
          {p.counts?.[type]} in {locationName(p)}
        </Button>
      ))}
    </div>
  )
}

// In place of a person's own keys. The API has them only for members of the project (else 404) whose role includes them
// (else 403): access that was given to somebody does not count.
export function NoKeysOfYourOwn({ what, error }: { what: string; error: Error | null }) {
  if (error instanceof ApiError && error.status === 403) return <EmptyState title={`${what} are not part of your role`} hint={error.message} />
  return <EmptyState title={`${what} are for project members`}
    hint="Only members of this project can have their own. You are here through access that was given to you: ask somebody who manages the members for a service account." />
}

export function EmptyState({
  icon: Icon,
  title,
  hint,
  action,
  resourceType,
}: {
  icon?: LucideIcon
  title: string
  hint?: string
  resourceType?: string
  action?: ReactNode
}) {
  const selection = useContext(LocationContext)
  return (
    <Empty className="border border-dashed border-border-strong/50">
      <EmptyHeader>
        {Icon ? (
          <EmptyMedia variant="icon">
            <Icon strokeWidth={1.5} />
          </EmptyMedia>
        ) : null}
        <EmptyTitle>{resourceType && selection ? `${title} in ${locationName(selection.current)}` : title}</EmptyTitle>
        {resourceType && <Elsewhere type={resourceType} />}
        {hint ? <EmptyDescription>{hint}</EmptyDescription> : null}
      </EmptyHeader>
      {action ? <EmptyContent>{action}</EmptyContent> : null}
    </Empty>
  )
}
