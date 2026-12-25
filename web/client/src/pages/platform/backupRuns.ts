import { apiFetch, type CloudScope } from "@/lib/api"
import { timeAgo } from "@/lib/format"
import { restorableHere, type NamedBackup } from "./databaseRestore"

export type BackupRun = NamedBackup & { createdAt?: string; startedAt?: string; error?: string; sizeBytes?: number }
// One run has one start, whatever its line is called: a mariadb run becomes a file.
export const runKey = (b: BackupRun) => b.createdAt || b.name

export async function listBackups(pid: string, resourceId: string, scope?: CloudScope): Promise<BackupRun[]> {
  const data = await apiFetch<{ result: BackupRun[] }>(`/project/${pid}/cloud/${resourceId}/action`, {
    method: "POST", body: { action: "LIST_BACKUPS", data: {} }, cloud: scope,
  })
  if (!Array.isArray(data?.result) || data.result.some((b) => typeof b?.name !== "string" || !b.name ||
    (b.phase !== undefined && typeof b.phase !== "string") || (b.error !== undefined && typeof b.error !== "string"))) throw new Error("Backup history unavailable")
  return data.result
}

// How the last run of a MariaDB database went and when the newest backup in the store began: `last_backup` of its row.
export type LastBackup = { phase?: string; completed_at?: string }
export type BackupHealth = { state: "good" | "overdue" | "failed" | "unknown" | "none"; text: string }

const twoDays = 2 * 24 * 3600_000

// With a schedule for every day a backup is overdue after two days, counted from the creation while there is none.
export function backupHealth(last: LastBackup, schedule?: string, createdAt?: string, now = Date.now()): BackupHealth {
  const { phase, completed_at: at } = last
  if (phase === "unknown") return { state: "unknown", text: "Not known at the moment" }
  const text = at ? timeAgo(at) : "None yet"
  if (phase === "failed") return { state: "failed", text: `${text}, the last run failed` }
  const since = Date.parse(at || createdAt || "")
  if (/^\S+ \S+ \* \* \*$/.test(schedule ?? "") && now - since > twoDays) return { state: "overdue", text: `${text}, overdue` }
  return { state: at ? "good" : "none", text }
}

// Takes a backup of a database whose engine ships no log, before a change that deletes data. It is over only once a backup
// that began after the request is in the store and can be restored here. A run from before it can still be on its way, and
// lacks what was written since. Any later one will do, also a scheduled one: each is a full copy.
// It waits as long as that takes: a run is tried several times, and between two tries it reads as failed.
export async function backUpFirst(pid: string, resourceId: string, scope: CloudScope | undefined, say: (text: string) => void, signal: AbortSignal) {
  const answer = await apiFetch<{ requestedAt?: string }>(`/project/${pid}/cloud/${resourceId}/action`, {
    method: "POST", body: { action: "CREATE_BACKUP", data: {} }, cloud: scope,
  })
  signal.throwIfAborted()
  const asked = Date.parse(answer?.requestedAt ?? "")
  if (Number.isNaN(asked)) throw new Error("It is not known whether the backup was started, so nothing was removed. Look under Backups before you try again.")
  say("Backup requested. It has not started yet.")
  let file: BackupRun | undefined
  while (!file) {
    await new Promise((resolve) => { setTimeout(resolve, 15_000) })
    signal.throwIfAborted()
    let runs: BackupRun[]
    try {
      runs = (await listBackups(pid, resourceId, scope)).filter((b) => Date.parse(b.createdAt ?? "") >= asked)
    } catch {
      say("The backups cannot be listed at the moment. Trying again.")
      continue
    }
    file = runs.find((b) => b.phase === "completed")
    const { phase, error } = runs[0] ?? {}
    if (phase === "failed") say(`The backup failed${error ? `: ${error}` : ""}. Waiting for another try. If none succeeds, cancel and ask your operator.`)
    else if (phase === "pending") say(`The backup waits for a machine with room${error ? `: ${error}` : ""}.`)
    else if (phase === "running") say("The backup is running.")
  }
  const usable = await restorableHere(pid, resourceId, scope, file)
  signal.throwIfAborted()
  if (!usable) throw new Error("The backup is completed, but it cannot be restored at this location, so nothing was removed. Make a dump of the data first, or ask your operator.")
}
