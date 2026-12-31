// Human labels for the built-in admin roles. The API speaks in constants
// (SUPER_ADMIN, BILLING_ADMIN, ...); people read "Super admin". Custom roles
// are named by the operator who made them and are shown as named.
const BUILT_IN_LABELS: Record<string, string> = {
  SUPER_ADMIN: "Super admin",
  ADMIN: "Admin",
  SUPPORT: "Support",
  BILLING_ADMIN: "Billing admin",
  VIEWER: "Viewer",
  REVOKED: "No access",
}

export function adminRoleLabel(role: string): string
export function adminRoleLabel(role: string | undefined): string | undefined
export function adminRoleLabel(role: string | undefined): string | undefined {
  if (!role) return undefined
  return BUILT_IN_LABELS[role] ?? role
}
