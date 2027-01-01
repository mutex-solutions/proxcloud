import type { FunctionLimits } from "./types.js"

export type Installation = {
  id: number
  account: string
  repositories: { id: number; full_name: string; default_branch?: string }[] | null
}
export type BuildsGrant = { purpose: string; buildsEnabled?: boolean; installations: Installation[] | null }
export type SourceChoice = { linkId: string; repositoryId: number; branch: string; rootDir: string; dockerfile: string; autoDeploy: boolean; buildMethod?: "buildpacks" }
export type SourceBody = Omit<SourceChoice, "dockerfile" | "buildMethod"> & ({ dockerfile: string } | { buildMethod: "buildpacks" })
export type FunctionSource = SourceChoice & { repository: string; paused: boolean; head?: string; sourceError?: string; buildId?: string }
export type FunctionBuild = SourceChoice & {
  id: string; state: "QUEUED" | "BUILDING" | "BUILT" | "DEPLOYING" | "DEPLOYED" | "FAILED" | "SUPERSEDED"
  trigger: string; repository: string; commit: string; digest?: string; deploymentId?: string; reason?: string; createdAt: string; endedAt?: string
}
export type BuildLogs = { attempts: { archived: boolean; lost: boolean; stages: { phase: string; text: string; truncated: boolean }[] | null }[] }

export const emptySource: SourceChoice = { linkId: "", repositoryId: 0, branch: "", rootDir: "", dockerfile: "Dockerfile", autoDeploy: false }

// Linking and build execution are separate project allowlists. On older APIs only a
// successful history read for an actual function can establish the second capability.
export function offersBuilds(grant?: BuildsGrant, historyAvailable = false) {
  return grant?.purpose === "builds" && (grant.buildsEnabled === true || (grant.buildsEnabled === undefined && historyAvailable))
}

export const offersBuildpacks = (grant?: BuildsGrant, limits?: Pick<FunctionLimits, "buildpacks">) =>
  offersBuilds(grant) && limits?.buildpacks === true

export const buildMethodLabel = (s: SourceChoice) => s.buildMethod === "buildpacks" ? "Buildpacks" : "Dockerfile"

export function grantedRepos(grant?: BuildsGrant, purpose = "builds") {
  if (grant?.purpose !== purpose) return []
  return (grant.installations ?? []).filter(i => Number.isSafeInteger(i.id) && i.id > 0).flatMap(i =>
    (i.repositories ?? []).filter(r => Number.isSafeInteger(r.id) && r.id > 0).map(r => ({ ...r, linkId: String(i.id), account: i.account })))
}

export const hasRepo = (grant: BuildsGrant | undefined, s: SourceChoice) =>
  grantedRepos(grant).some(r => r.linkId === s.linkId && r.id === s.repositoryId)

// Rebuild the write shape: never echo the function's paused/head/buildId or other server fields.
export function sourceBody(grant: BuildsGrant | undefined, s: SourceChoice, buildpacksOffered = false): SourceBody | undefined {
  const buildMethod = s.buildMethod
  if (!hasRepo(grant, s) || !s.branch.trim() || (buildMethod && !buildpacksOffered)) return undefined
  return {
    linkId: s.linkId, repositoryId: s.repositoryId, branch: s.branch.trim(), rootDir: s.rootDir.trim(),
    ...(buildMethod ? { buildMethod } : { dockerfile: s.dockerfile.trim() || "Dockerfile" }), autoDeploy: s.autoDeploy,
  }
}
