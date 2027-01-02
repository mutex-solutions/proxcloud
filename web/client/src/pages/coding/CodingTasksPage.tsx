// Coding tasks: an agent works on a connected repository in a disposable sandbox of the project. Here the repositories,
// the model keys and the list of tasks.
import { useMemo, useState } from "react"
import type { ColumnDef } from "@tanstack/react-table"
import { toast } from "sonner"
import { Link } from "react-router-dom"
import { CodeXml, Plus } from "lucide-react"
import { DataTable } from "@/components/data-table"
import { sortableHeader } from "@/components/data-table-headers"
import { EmptyState } from "@/components/empty-state"
import { PageHeader } from "@/components/layout/PageHeader"
import { LoadError } from "@/components/load-error"
import { StatusBadge } from "@/components/status-badge"
import { Button } from "@/components/ui/button"
import { timeAgo } from "@/lib/format"
import { useProjectId } from "@/lib/hooks"
import { GitHubConnect } from "@/pages/platform/GitHubConnect"
import { CodingKeys } from "./CodingKeys"
import { NewCodingTaskDialog } from "./NewCodingTaskDialog"
import { codingTaskLink, pullUrl, taskState, useCodingKeys, useCodingOptions, useCodingTasks, type CodingAgent, type CodingKeyKind, type CodingTask } from "./useCoding"

const NO_AGENTS: CodingAgent[] = []
const NO_KINDS: CodingKeyKind[] = []

// Another project is another page: open dialogs, typed text and late answers stay with the former one.
export default function CodingTasksPage() {
  const pid = useProjectId()
  return <CodingTasks key={pid} pid={pid} />
}

function CodingTasks({ pid }: { pid: string }) {
  const options = useCodingOptions(pid)
  const keys = useCodingKeys(pid)
  const tasks = useCodingTasks(pid)
  const [creating, setCreating] = useState(false)
  const [addingKey, setAddingKey] = useState(false)
  const agents = options.data?.agents ?? NO_AGENTS
  const connected = !!options.data?.repositories?.length
  const placed = !!options.data?.places?.some((p) => p.agents.length)

  const columns = useMemo<ColumnDef<CodingTask, any>[]>(() => [
    {
      id: "title", accessorFn: (t) => t.title, header: sortableHeader("Task"),
      cell: ({ row }) => <Link className="font-medium underline" to={codingTaskLink(pid, row.original.id)}>{row.original.title}</Link>,
    },
    {
      id: "repository", accessorFn: (t) => t.repository.fullName, header: sortableHeader("Repository"),
      cell: ({ row, getValue }) => (
        <div className="grid">
          <span>{getValue()}</span>
          <span className="font-mono text-xs text-muted-foreground">{row.original.branch}</span>
        </div>
      ),
    },
    { id: "agent", accessorFn: (t) => agents.find((a) => a.id === t.agent)?.title ?? t.agent, header: sortableHeader("Agent") },
    {
      id: "state", accessorFn: (t) => taskState(t.state).label, header: sortableHeader("State"),
      cell: ({ row }) => <StatusBadge {...taskState(row.original.state)} />,
    },
    { id: "started", accessorFn: (t) => t.createdAt, header: sortableHeader("Started"), cell: ({ getValue }) => <span className="text-sm text-muted-foreground">{timeAgo(getValue())}</span> },
    {
      id: "pull", header: "Pull request", enableSorting: false,
      cell: ({ row }) => {
        const url = pullUrl(row.original)
        return url ? <a className="underline" href={url} target="_blank" rel="noreferrer">{row.original.pull!.number ? `#${row.original.pull!.number}` : "Branch"}</a> : "—"
      },
    },
  ], [agents, pid])

  const newTask = (
    <Button disabled={!connected || !placed} onClick={() => setCreating(true)}><Plus aria-hidden="true" /> New coding task</Button>
  )
  // The next step of somebody who has no task yet.
  const next = !placed ? (
    <EmptyState icon={CodeXml} title="No location runs coding agents yet" hint="Your operator has to add an agent's template to a sandbox location of this project." />
  ) : !connected ? (
    <EmptyState icon={CodeXml} title="First, connect GitHub" hint="Choose the repositories under GitHub repositories below. Then add a key and start a task." />
  ) : keys.error && !keys.data ? (
    <LoadError subject="keys" error={keys.error} retry={keys.refetch} />
  ) : !keys.data?.length ? (
    <EmptyState
      icon={CodeXml} title="Next, add a key" hint="The agent works with your own API key of a model vendor. Then start a task."
      action={<Button onClick={() => setAddingKey(true)}><Plus aria-hidden="true" /> Add a key</Button>}
    />
  ) : (
    <EmptyState icon={CodeXml} title="Start the first task" hint="Choose a repository and an agent, and say what should change." action={newTask} />
  )

  return (
    <>
      <PageHeader
        title="Coding tasks"
        eyebrow="Platform"
        description="An agent changes a copy of your repository in a disposable sandbox. You read the change before anything reaches GitHub."
        actions={newTask}
      />
      <div className="grid gap-8">
        {options.error && <p role="alert" className="text-sm text-destructive-text">Coding tasks could not be loaded: {options.error.message}</p>}
        {tasks.data?.length === 0 && options.data && !keys.isLoading ? next : tasks.data?.length === 0 && options.error ? null : (
          <DataTable columns={columns} data={tasks.data} isLoading={tasks.isLoading || (!tasks.data?.length && !tasks.error)} error={tasks.data ? null : tasks.error} />
        )}
        <GitHubConnect pid={pid} purpose="agents" />
        <CodingKeys pid={pid} kinds={options.data?.keyKinds ?? NO_KINDS} adding={addingKey} onAdding={setAddingKey} />
      </div>
      {creating && options.data && (
        <NewCodingTaskDialog
          pid={pid} options={options.data} onClose={() => setCreating(false)}
          onStarted={() => { setCreating(false); toast.success("Coding task started") }}
        />
      )}
    </>
  )
}
