import type { DatabaseEngineOffer } from "@/lib/types"
import { chartAtLeast } from "./backupPolicy"

export const IDENT_RE = /^[a-z][a-z0-9_]{0,30}$/
export const postgres: Record<string, string> = { queryStatistics: "Query statistics", pgaudit: "pgAudit", postgis: "PostGIS", pg_cron: "pg_cron" }
export const profiles = ["locales", "metadata_lock_info", "query_response_time"]

type Option = { status: "APPLYING" | "APPLIED" | "FAILED" | "PAUSED"; database?: string; paused?: boolean; sql_version?: string }
type Plugins = { requested: string[]; verified: string[] | null; instances: number; verified_instances: number; status: "PENDING" | "FAILED" | "VERIFIED" }
type RuntimeDatabase = {
  engine?: string; version?: string; chart_version?: string; replicas?: number; status?: string; system_image_updating?: boolean
  postgresql_options?: Record<string, Option>; query_statistics?: boolean; mariadb_plugins?: Plugins
}
export type RuntimeCatalog = {
  database: string; databases: string[]; options?: Record<string, "applying" | "available" | "paused" | "unavailable">
  queryStatistics?: "available" | "unavailable"
}
export type RuntimeProps = {
  db: RuntimeDatabase
  choices: string[]
  manage: boolean // this location's provider takes changes, whatever it still offers
  act: (action: string, data: Record<string, unknown>) => Promise<{ result?: unknown }>
  onUpdated: (updating: boolean) => void
}

// The service may already offer a newer chart than the one running this database.
export function runtimeChoices(db: RuntimeDatabase, offer?: DatabaseEngineOffer) {
  const version = db.version
  const chart = db.chart_version?.replace(/^v/, "")
  if (!version || !offer || offer.closed || !chart || !/^\d+\.\d+\.\d+($|[-+])/.test(chart)) return []
  if (db.engine === "mariadb" && version === "11.8" && chartAtLeast(chart, "0.8.0")) {
    const offered = offer.pluginProfiles?.[version]
    return profiles.filter((name) => Array.isArray(offered) && offered.includes(name))
  }
  if (db.engine !== "postgresql" || version !== "18") return []
  return Object.keys(postgres).filter((name) => {
    if (name === "queryStatistics") return chartAtLeast(chart, "0.7.5") && Array.isArray(offer.queryStatisticsVersions) && offer.queryStatisticsVersions.includes(version)
    const sqlVersion = offer.runtimeOptions?.[version]?.[name]
    return chartAtLeast(chart, "0.8.0") && typeof sqlVersion === "string" && sqlVersion.length > 0
  })
}

// The row covers all instances. LIST_EXTENSIONS also checks the writer for the selected database.
export function postgresStatus(name: string, db: RuntimeDatabase, catalog?: RuntimeCatalog) {
  const option = db.postgresql_options?.[name]
  const live = catalog?.options?.[name] ?? (name === "queryStatistics" ? catalog?.queryStatistics : undefined)
  if (!option && !live && !(name === "queryStatistics" && db.query_statistics)) return "Not requested"
  if (option?.status === "FAILED") return "Failed"
  if (option?.status === "APPLYING" || live === "applying") return "Pending"
  if (option?.status === "PAUSED" || option?.paused || live === "paused") return "Paused"
  if (db.status !== "READY" || db.system_image_updating) return "Pending"
  if (live === "unavailable") return "Unavailable"
  return option?.status === "APPLIED" && live === "available" ? "Applied" : "Not verified"
}
