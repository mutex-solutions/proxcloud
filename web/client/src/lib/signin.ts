// Where a sign-in comes back to. The page that asked for it is carried in the sign-in's own state and
// restored only as a path of this console: anything else goes to "/". Provider aliases are never read
// from the URL: the sign-in page takes them from GET /auth/providers and /auth/sso/discover only.

// safeReturnPath is raw when raw is a path on the console's own origin that starts with exactly one
// "/", else "/".
export function safeReturnPath(raw: unknown): string {
  if (typeof raw !== "string" || !raw.startsWith("/") || raw.startsWith("//") || raw.startsWith("/\\")) return "/"
  try {
    const u = new URL(raw, window.location.origin)
    if (u.origin !== window.location.origin || u.pathname.startsWith("//")) return "/"
    return u.pathname + u.search + u.hash
  } catch {
    return "/"
  }
}

// An invitation's link: /join-project, /join-organization (?invite-token=…) or /join/<token>.
export const isInvitationPath = (path: string) => /^\/join(-project|-organization)?(\/|\?|$)/.test(path)

// "Switch account" signs out, and Keycloak sends the browser back to "/": the page to come back to
// after the next sign-in is kept for this tab until that sign-in starts.
const REMEMBERED = "proxcloud.returnTo"

export function rememberReturnPath(path: string) {
  try {
    sessionStorage.setItem(REMEMBERED, safeReturnPath(path))
  } catch {
    // storage blocked: the next sign-in comes back to "/"
  }
}

export function rememberedReturnPath(): string | null {
  try {
    const p = sessionStorage.getItem(REMEMBERED)
    return p === null ? null : safeReturnPath(p)
  } catch {
    return null
  }
}

export function forgetReturnPath() {
  try {
    sessionStorage.removeItem(REMEMBERED)
  } catch {
    // nothing kept
  }
}

// Set by the sign-in callback, taken once by the router (App.tsx).
let pending = ""

export function setReturnPath(state: unknown) {
  pending = safeReturnPath((state as { returnTo?: unknown } | null | undefined)?.returnTo)
}

export function takeReturnPath(): string {
  const p = pending
  pending = ""
  return p
}
