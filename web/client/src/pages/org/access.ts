// The built-in role without any right (internal/platform/rbac). A customer's own BASIC is another role.
export const BASIC = "Basic"

// The roles to offer for a new choice. The API goes on listing Basic while somebody has it, also when the operator has
// switched access grants off and it can no longer be given. grants undefined: not known, so as the API lists them.
export const offeredRoles = <R extends { name: string; builtIn: boolean }>(roles: R[], grants?: boolean) =>
  roles.filter((r) => grants !== false || !r.builtIn || r.name !== BASIC)

// A role that is selected already stays in its list when it can no longer be chosen: an empty select would hide it, and
// the next save would change it.
export const withSelected = (names: string[], role?: string) => (!role || names.includes(role) ? names : [...names, role])

export const DAY = 86_400_000

// What EndPicker chooses: a number of days, "date", or a choice of the form itself ("none", "keep").
export type End = { choice: string; date: string }

// A chosen date ends at 23:59:59 UTC. A choice that is no number of days has no time of its own.
export function endTime({ choice, date }: End): string | undefined {
  if (choice === "date") return `${date}T23:59:59Z`
  return Number(choice) > 0 ? new Date(Date.now() + Number(choice) * DAY).toISOString() : undefined
}

export function memberName(m: { firstName?: string; lastName?: string }, fallback = "—") {
  return [m.firstName, m.lastName].filter(Boolean).join(" ") || fallback
}

// What the person's own role allows at each place, without access given to them. Absent: nothing to give there.
export type Rights = Partial<Record<"project" | "organization", string[]>>
