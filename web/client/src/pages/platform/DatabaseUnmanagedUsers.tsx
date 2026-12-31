import { useState } from "react"
import { useMutation, useQuery } from "@tanstack/react-query"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"

type Props = {
  identity: string
  act: (action: string, data?: Record<string, unknown>) => Promise<{ result?: unknown }>
}

// The roles of a PostgreSQL database that can sign in and are not in the list of users: removed before a removal locked
// them out, brought back by a restore, or made with SQL. The database is asked when the tab opens.
export function DatabaseUnmanagedUsers({ identity, act }: Props) {
  const [target, setTarget] = useState("")
  const list = useQuery({
    queryKey: ["database-unmanaged-users", identity], retry: false, staleTime: 0, gcTime: 0,
    queryFn: async () => {
      const users = ((await act("LIST_UNMANAGED_USERS")).result as { users?: unknown } | undefined)?.users
      if (!Array.isArray(users)) throw new Error("Could not read which other users can sign in.")
      return users as string[]
    },
  })
  const remove = useMutation({
    retry: false,
    mutationFn: (username: string) => act("REMOVE_UNMANAGED_USER", { username }),
    onSuccess: (_, username) => {
      toast.success(`${username} can no longer sign in`)
      setTarget("")
      void list.refetch()
    },
  })
  function select(name: string) {
    remove.reset()
    setTarget(name)
  }
  if (!list.error && !list.data?.length) return null
  return (
    <section className="grid gap-2 border p-3 text-sm" aria-label="Users that are not managed here">
      <div className="text-xs text-muted-foreground">Can still sign in, not managed here</div>
      {list.error ? (
        <div role="alert" className="grid gap-2 [overflow-wrap:anywhere]">
          <p>{list.error.message}</p>
          <p>To look yourself, connect with the details under Connection:</p>
          <code>SELECT rolname FROM pg_roles WHERE rolcanlogin;</code>
          <div><Button size="sm" variant="outline" disabled={list.isFetching} onClick={() => void list.refetch()}>Try again</Button></div>
        </div>
      ) : <>
        <p className="text-muted-foreground">
          These users are in the database, but not in the list above. You may have removed them before, a restore brought them
          back, or somebody made them with SQL.
        </p>
        <ul className="divide-y">
          {list.data!.map((name) => (
            <li key={name} className="flex items-center justify-between gap-2 py-2">
              <bdi className="min-w-0 font-mono [overflow-wrap:anywhere]">{name}</bdi>
              <Button size="sm" variant="outline" aria-label={`Remove ${name}`} onClick={() => select(name)}>Remove</Button>
            </li>
          ))}
        </ul>
      </>}
      {target && (
        <Dialog open onOpenChange={(open) => !open && !remove.isPending && select("")}>
          <DialogContent>
            <DialogHeader>
              <DialogTitle>Remove <bdi className="[overflow-wrap:anywhere]">{target}</bdi>?</DialogTitle>
              <DialogDescription>
                The user can no longer sign in, and its open connections end. Applications that use it stop working. The tables and
                other objects it owns stay.
              </DialogDescription>
            </DialogHeader>
            {remove.error && <p role="alert" className="text-sm text-destructive">{remove.error.message}</p>}
            <DialogFooter>
              <Button variant="outline" disabled={remove.isPending} onClick={() => select("")}>Cancel</Button>
              <Button variant="destructive" disabled={remove.isPending} onClick={() => remove.mutate(target)}>
                {remove.isPending ? "Removing…" : "Remove"}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}
    </section>
  )
}
