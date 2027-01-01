// The in-memory "database": mutable state seeded from fixtures so that
// create/delete/action flows behave statefully within a session.
import type { CloudResource, Project } from "@/lib/types"
import { seedCloudResources, seedSandboxTemplates, bucketObjects, s3Keys } from "./fixtures/cloud"
import { projects } from "./fixtures/platform"
import { cards, promoCredits, savingsContracts } from "./fixtures/billing"
import { accessGrants, accessGroupMembers, accessGroups, orgMembers, projectMembers, orgRoles } from "./fixtures/people"

let counter = 1000

declare global {
  // Undefined leaves workload identity off; null simulates an API without access switches.
  var __mockWorkloadIdentity: boolean | null | undefined
}

// What the operator has switched on. __mockAccess: a spec's own answer, null for an API that does not know the switches.
// __mockWorkloadIdentity sets only that switch.
export function accessSwitches() {
  const set = (globalThis as { __mockAccess?: { grants: boolean; workloadIdentity: boolean } | null }).__mockAccess
  const workloadIdentity = globalThis.__mockWorkloadIdentity
  if (set === null || workloadIdentity === null) return null
  const access = set ?? { grants: true, workloadIdentity: false }
  return { ...access, workloadIdentity: workloadIdentity ?? access.workloadIdentity }
}

export const db = {
  cloud: seedCloudResources() as CloudResource[],
  kubernetesPlatformVersion: "0.1.13",
  projects: structuredClone(projects) as Project[],
  sandboxTemplates: seedSandboxTemplates(),
  bucketObjects: structuredClone(bucketObjects),
  s3Keys: structuredClone(s3Keys),
  cards: structuredClone(cards),
  promoCredits: structuredClone(promoCredits),
  savingsContracts: structuredClone(savingsContracts),
  orgMembers: structuredClone(orgMembers),
  projectMembers: structuredClone(projectMembers),
  orgRoles: structuredClone(orgRoles),
  accessGrants: structuredClone(accessGrants),
  accessGroups: structuredClone(accessGroups),
  accessGroupMembers: structuredClone(accessGroupMembers),

  nextId(prefix: string) {
    return `${prefix}-${++counter}`
  },
}
