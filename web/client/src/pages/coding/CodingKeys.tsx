// The model keys of a project's coding tasks: list, add, delete. The API never gives a value back.
import { useId, useMemo, useRef, useState, type FormEvent } from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import { Plus, Trash2 } from "lucide-react"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { Button } from "@/components/ui/button"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { apiFetch } from "@/lib/api"
import { timeAgo } from "@/lib/format"
import { codingKeysKey, codingPath, useCodingKeys, type CodingKey, type CodingKeyKind } from "./useCoding"

// Used by the dialog of this list and inside the form of a new task, there with only the kinds that fit its agent.
export function AddKeyForm({ pid, kinds, onSaved, onCancel }: {
  pid: string
  kinds: CodingKeyKind[]
  onSaved: (key: CodingKey) => void
  onCancel: () => void
}) {
  const id = useId()
  const qc = useQueryClient()
  const [name, setName] = useState("")
  const [chosen, setChosen] = useState("")
  const [value, setValue] = useState("")
  const kind = kinds.find((k) => k.id === chosen) ?? (kinds.length === 1 ? kinds[0] : undefined)
  // A mutation keeps its variables as long as the form is open, also after a refusal: the value is handed over beside them.
  const handed = useRef("")
  const save = useMutation({
    gcTime: 0, // nothing of it outlives the form
    networkMode: "always", // without a connection it fails now: a queued one would send the key after the form is closed
    mutationFn: (named: { name: string; kind: string }) => {
      const body = { ...named, value: handed.current }
      handed.current = ""
      return apiFetch<CodingKey>(`${codingPath(pid)}/keys`, { method: "POST", body })
    },
    onSuccess: () => { void qc.invalidateQueries({ queryKey: codingKeysKey(pid) }) }, // not waited for: a read does wait for the connection
    onError: (e) => toast.error(e.message), // the form may be closed by now
  })
  const ready = !!kind && !!name.trim() && !!value.trim() && !save.isPending
  const submit = (e: FormEvent) => {
    e.preventDefault()
    if (!ready) return
    handed.current = value.trim()
    // onSaved is given here, not above: it does not run once this form is gone.
    save.mutate({ name: name.trim(), kind: kind.id }, { onSuccess: onSaved })
    setValue("")
  }
  return (
    <form className="grid gap-4" aria-label="Add a model key" onSubmit={submit}>
      <div className="grid gap-2">
        <Label htmlFor={`${id}-kind`}>Kind of key</Label>
        <Select value={kind?.id ?? ""} onValueChange={setChosen}>
          <SelectTrigger id={`${id}-kind`}><SelectValue placeholder="Choose a vendor" /></SelectTrigger>
          <SelectContent>{kinds.map((k) => <SelectItem key={k.id} value={k.id}>{k.title}</SelectItem>)}</SelectContent>
        </Select>
        {kind?.help && <p className="text-xs text-muted-foreground">{kind.help}</p>}
      </div>
      <div className="grid gap-2">
        <Label htmlFor={`${id}-name`}>Key name</Label>
        <Input id={`${id}-name`} value={name} maxLength={60} autoComplete="off" onChange={(e) => setName(e.target.value)} placeholder="team-key" />
      </div>
      <div className="grid gap-2">
        <Label htmlFor={`${id}-value`}>API key</Label>
        <Input
          id={`${id}-value`} type="password" autoComplete="off" spellCheck={false} maxLength={512}
          value={value} onChange={(e) => setValue(e.target.value)} aria-describedby={`${id}-risk`}
        />
        <p id={`${id}-risk`} className="text-sm text-muted-foreground">
          This key is put into the sandbox of each run. The agent, the code in the repository, and everyone who can manage
          this project can read it while the sandbox runs. Use a key with a spending limit. Your vendor bills you for the
          model.
        </p>
      </div>
      {save.error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">{save.error.message}. Enter the key again.</p>}
      <div className="flex flex-wrap justify-end gap-2">
        <Button type="button" variant="outline" onClick={onCancel}>Cancel</Button>
        <Button type="submit" disabled={!ready}>{save.isPending ? "Saving…" : "Save key"}</Button>
      </div>
    </form>
  )
}

export function CodingKeys({ pid, kinds, adding, onAdding }: {
  pid: string
  kinds: CodingKeyKind[]
  adding: boolean
  onAdding: (open: boolean) => void
}) {
  const qc = useQueryClient()
  const keys = useCodingKeys(pid)
  const [toDelete, setToDelete] = useState<CodingKey | null>(null)
  const [deleted, setDeleted] = useState("")
  const del = useMutation({
    networkMode: "always",
    mutationFn: (key: CodingKey) => apiFetch(`${codingPath(pid)}/keys/${encodeURIComponent(key.id)}`, { method: "DELETE" }),
    onSettled: () => { void qc.invalidateQueries({ queryKey: codingKeysKey(pid) }) },
  })
  const closeDelete = () => { del.reset(); setToDelete(null) }

  const columns = useMemo<ColumnDef<CodingKey, any>[]>(() => [
    { id: "name", accessorFn: (k) => k.name, header: sortableHeader("Name"), cell: ({ getValue }) => <span className="font-medium">{getValue()}</span> },
    { id: "kind", accessorFn: (k) => kinds.find((x) => x.id === k.kind)?.title ?? k.kind, header: sortableHeader("Kind") },
    { id: "created", accessorFn: (k) => k.createdAt, header: sortableHeader("Added"), cell: ({ getValue }) => <span className="text-sm text-muted-foreground">{timeAgo(getValue())}</span> },
    {
      id: "actions", header: () => null, enableSorting: false, meta: { width: "w-28" },
      cell: ({ row }) => (
        <div className="flex justify-end">
          <Button variant="ghost" size="sm" onClick={() => setToDelete(row.original)} aria-label={`Delete key ${row.original.name}`}>
            <Trash2 aria-hidden="true" /> Delete
          </Button>
        </div>
      ),
    },
  ], [kinds])

  return (
    <section className="grid gap-3" aria-label="Model keys">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="font-medium">Model keys</h2>
        <Button variant="outline" disabled={!kinds.length} onClick={() => { setDeleted(""); onAdding(true) }}><Plus aria-hidden="true" /> Add key</Button>
      </div>
      {deleted && <p role="status" className="text-sm">The key {deleted} is deleted here. End the key at your vendor too.</p>}
      <DataTable columns={columns} data={keys.data} isLoading={keys.isLoading} error={keys.error} empty="No keys yet. An agent needs an API key of its model vendor." />

      <Dialog open={adding} onOpenChange={onAdding}>
        <DialogContent className="max-h-[90dvh] grid-cols-1 overflow-y-auto">
          <DialogHeader>
            <DialogTitle>Add a model key</DialogTitle>
            <DialogDescription>Everyone who can manage this project can start tasks with it.</DialogDescription>
          </DialogHeader>
          <AddKeyForm pid={pid} kinds={kinds} onSaved={() => onAdding(false)} onCancel={() => onAdding(false)} />
        </DialogContent>
      </Dialog>

      <Dialog open={!!toDelete} onOpenChange={(open) => !open && !del.isPending && closeDelete()}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete key?</DialogTitle>
            <DialogDescription>
              {toDelete ? `New runs cannot use "${toDelete.name}" any more. While a run uses it, it cannot be deleted: wait for the run to end, or stop it first.` : ""}
            </DialogDescription>
          </DialogHeader>
          {del.error && <p role="alert" className="text-sm text-destructive-text wrap-anywhere">{del.error.message}</p>}
          <DialogFooter>
            <Button variant="outline" disabled={del.isPending} onClick={closeDelete}>Cancel</Button>
            <Button
              variant="destructive" disabled={del.isPending}
              onClick={() => toDelete && del.mutate(toDelete, { onSuccess: () => { setDeleted(`"${toDelete.name}"`); setToDelete(null) } })}
            >
              {del.isPending ? "Deleting…" : "Delete"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </section>
  )
}
