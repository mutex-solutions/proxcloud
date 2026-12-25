import { ApiError, apiFetch, type CloudScope } from "@/lib/api"
import { timeAgo } from "@/lib/format"
import type { CloudResource } from "@/lib/types"

export type BackupRun = { name: string; phase?: string; createdAt?: string; startedAt?: string; finishedAt?: string; error?: string; sizeBytes?: number }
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

// Which database it is, its logical databases, its users and what they may use: a change of these sends the whole list.
function accessKey(row?: CloudResource) {
  const db = row?.data?.database
  type Entry = { name: string; databases?: string[] }
  return JSON.stringify([row?.externalId, db?.created_at,
    ((db?.databases ?? []) as Entry[]).map((x) => x.name).sort(),
    ((db?.users ?? []) as Entry[]).map((u) => [u.name, ...(u.databases ?? []).toSorted()].join(" ")).sort()])
}

// Takes a backup of a database whose engine ships no log, before a change that deletes data. It is over only once a backup
// that was not there or on its way before is in the store, and the database still has the databases and users of `opened`.
// It waits as long as that takes: a run is tried several times, and between two tries it reads as failed.
export async function backUpFirst(pid: string, opened: CloudResource, scope: CloudScope | undefined, say: (text: string) => void, signal: AbortSignal) {
  const path = `/project/${pid}/cloud/${opened.id}`
  const known = new Set((await listBackups(pid, opened.id, scope)).map(runKey))
  signal.throwIfAborted()
  await apiFetch(`${path}/action`, { method: "POST", body: { action: "CREATE_BACKUP", data: {} }, cloud: scope })
  say("Backup requested. It has not started yet.")
  for (;;) {
    await new Promise((resolve) => { setTimeout(resolve, 15_000) })
    signal.throwIfAborted()
    let runs: BackupRun[]
    try {
      runs = (await listBackups(pid, opened.id, scope)).filter((b) => !known.has(runKey(b)))
    } catch {
      say("The backups cannot be listed at the moment. Trying again.")
      continue
    }
    if (runs.some((b) => b.phase === "completed")) break
    const { phase, error } = runs[0] ?? {}
    if (phase === "failed") say(`The backup failed${error ? `: ${error}` : ""}. Waiting for another try. If none succeeds, cancel and ask your operator.`)
    else if (phase === "pending") say(`The backup waits for a machine with room${error ? `: ${error}` : ""}.`)
    else if (phase) say("The backup is running.")
  }
  const fresh = await apiFetch<CloudResource>(path, { cloud: scope })
  signal.throwIfAborted()
  if (accessKey(fresh) !== accessKey(opened)) {
    throw new ApiError(409, 409, "The databases or users changed while the backup ran. Nothing was removed. Close this window and review them.")
  }
}
