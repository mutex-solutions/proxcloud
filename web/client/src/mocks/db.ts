// The in-memory "database": mutable state seeded from fixtures so that
// create/delete/action flows behave statefully within a session.
import type { CloudResource, Project } from "@/lib/types"
import { seedCloudResources, seedSandboxTemplates, bucketObjects, s3Keys } from "./fixtures/cloud"
import { projects } from "./fixtures/platform"
import { cards, promoCredits, savingsContracts } from "./fixtures/billing"
import { orgMembers, projectMembers, orgRoles } from "./fixtures/people"

let counter = 1000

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

  nextId(prefix: string) {
    return `${prefix}-${++counter}`
  },
}
