import { Button } from "@/components/ui/button"

// "Load more" footer for keyset-paged (cursor) lists — walks the server's
// paging.nextMarker (see useCursorList). Pair with a DataTable rendered with
// pagination={false}, or a bare Table. Hidden while there is no row and no further page: a
// page that filters its rows can show none of the first ones.
export function LoadMore({
  hasNextPage,
  isFetching,
  onClick,
  count,
  noun,
}: {
  hasNextPage?: boolean
  isFetching: boolean
  onClick: () => void
  count: number
  noun: string
}) {
  if (count === 0 && !hasNextPage) return null
  return (
    <div className="mt-3 flex min-h-8 flex-wrap items-center justify-between gap-x-4 gap-y-2">
      <p className="font-mono text-xs text-muted-foreground tabular-nums">
        {count} {noun}
        {count === 1 ? "" : "s"} loaded{hasNextPage ? "" : " · end"}
      </p>
      {hasNextPage ? (
        <Button variant="outline" size="sm" onClick={onClick} disabled={isFetching}>
          {isFetching ? "Loading…" : "Load more"}
        </Button>
      ) : null}
    </div>
  )
}
