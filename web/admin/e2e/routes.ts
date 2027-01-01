// Route manifest for validation: every admin route from src/App.tsx, with
// mock-fixture params resolved (ids live in src/mocks/fixtures). Drives the
// screenshot matrix, the axe matrix, and the nothing-skipped tracking during
// the restyle. e2e/route-manifest.spec.ts holds it to the router: an entry per
// route, and no entry the router redirects.
export type RouteEntry = {
  /** Path with mock fixture ids inlined (see src/mocks/fixtures). */
  path: string
  name: string
  hasTable?: boolean
  hasChart?: boolean
  hasDialogs?: boolean
  /** Public route (no auth chrome). */
  public?: boolean
  /** The path the app sends this one to (an index or alias route). The matrices skip it: the target has its own entry. */
  redirectsTo?: string
}

export const routes: RouteEntry[] = [
  { path: "/", name: "home", redirectsTo: "/dashboard" },
  { path: "/dashboard", name: "dashboard", hasChart: true },

  // Client area
  { path: "/clients/users", name: "users", hasTable: true, hasDialogs: true },
  { path: "/clients/users/usr-0001", name: "user-detail", hasTable: true, hasDialogs: true },
  { path: "/clients/organizations", name: "organizations", hasTable: true },
  { path: "/clients/organizations/org-0001", name: "organization-detail", hasTable: true },
  { path: "/clients/billing-profiles", name: "billing-profiles", hasTable: true },
  { path: "/clients/billing-profiles/bp-0001", name: "billing-profile-detail", hasTable: true, hasDialogs: true },
  { path: "/clients/projects", name: "projects", hasTable: true, hasDialogs: true },
  { path: "/clients/projects/prj-0001", name: "project-detail", hasTable: true, hasDialogs: true },
  { path: "/clients/projects/prj-0001?tab=quota", name: "project-detail-quota", hasTable: true },
  { path: "/clients/bills", name: "bills", hasTable: true },
  { path: "/clients/transactions", name: "transactions", hasTable: true, hasDialogs: true },
  { path: "/clients/account-credits", name: "account-credits", hasTable: true, hasDialogs: true },
  { path: "/clients/bank-transfers", name: "bank-transfers", hasTable: true, hasDialogs: true },
  { path: "/clients/validations", name: "validations", hasTable: true, hasDialogs: true },
  { path: "/clients/cloud-resources", name: "cloud-resources", hasTable: true },
  { path: "/clients/cloud-resources/cr-0001", name: "cloud-resource-detail" },

  // Billing setup
  { path: "/system/price-plans", name: "price-plans", hasTable: true, hasDialogs: true },
  { path: "/system/price-plans/pp-0001", name: "price-plan-detail", hasTable: true, hasDialogs: true },
  { path: "/system/taxes", name: "taxes", hasTable: true, hasDialogs: true },
  { path: "/system/savings-plans", name: "savings-plans", hasTable: true, hasDialogs: true },
  { path: "/system/promotions", name: "promotions", hasTable: true, hasDialogs: true },

  // Platform
  { path: "/setup", name: "setup" },
  { path: "/setup?tab=connect", name: "setup-connect" },
  { path: "/setup?tab=network", name: "setup-network" },
  { path: "/setup?tab=storage", name: "setup-storage" },
  { path: "/setup?tab=templates", name: "setup-templates" },
  { path: "/setup?tab=catalog", name: "setup-catalog" },
  { path: "/setup?tab=golive", name: "setup-golive" },
  { path: "/setup?tab=managed", name: "setup-managed" },
  // Where the API sends an install without a platform configuration.
  { path: "/onboarding", name: "onboarding", redirectsTo: "/setup" },
  // Managed services: the mock starts in the state ?mock-platform names (src/mocks/handlers/platform.ts).
  { path: "/platform", name: "platform" },
  { path: "/platform?mock-platform=disabled", name: "platform-disabled" },
  { path: "/platform?mock-platform=draft", name: "platform-draft" },
  { path: "/platform?mock-platform=failed", name: "platform-failed" },
  { path: "/platform?mock-platform=ready", name: "platform-ready" },
  { path: "/system/cloud-providers", name: "cloud-providers", hasTable: true, hasDialogs: true },
  { path: "/system/cloud-providers/svc-proxmox-01", name: "cloud-provider-detail", hasTable: true, hasDialogs: true },
  { path: "/system/physical-servers", name: "physical-servers", hasTable: true, hasDialogs: true },
  { path: "/system/physical-servers?tab=nodes", name: "physical-servers-nodes", hasTable: true, hasDialogs: true },
  { path: "/system/physical-servers?tab=settings", name: "physical-servers-settings", hasTable: true, hasDialogs: true },
  { path: "/system/migration", name: "migration", hasTable: true, hasDialogs: true },
  { path: "/system/template-updates", name: "template-updates", hasTable: true, hasDialogs: true },
  { path: "/system/reverse-dns", name: "reverse-dns", hasTable: true, hasDialogs: true },
  { path: "/system/runners", name: "runners", hasTable: true, hasDialogs: true },
  { path: "/system/catalog", name: "catalog", hasTable: true, hasDialogs: true },
  { path: "/system/pve-flavors", name: "pve-flavors", hasTable: true, hasDialogs: true },
  { path: "/system/apps", name: "apps", hasTable: true, hasDialogs: true },
  { path: "/system/templates", name: "templates", hasDialogs: true },
  { path: "/system/integrations", name: "integrations", hasDialogs: true },
  { path: "/system/configuration", name: "configuration", hasDialogs: true },
  { path: "/system/billing-configuration", name: "billing-configuration", hasDialogs: true },
  { path: "/system/menu", name: "menu", hasTable: true, hasDialogs: true },
  { path: "/system/roles", name: "roles", hasTable: true, hasDialogs: true },
  { path: "/system/hmac-keys", name: "hmac-keys", hasTable: true, hasDialogs: true },
  { path: "/system/sso", name: "sso", hasDialogs: true },
  { path: "/system/sign-in-providers", name: "sign-in-providers", hasTable: true },
  { path: "/audit", name: "audit", hasTable: true, hasDialogs: true },

  // Public docs
  { path: "/docs", name: "docs", public: true },
  { path: "/docs/platform-admin/billing/price-plans", name: "docs-article", public: true },
]

export const themes = ["light", "dark"] as const
export type Theme = (typeof themes)[number]
