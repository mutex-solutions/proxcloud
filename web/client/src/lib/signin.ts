// Where a sign-in comes back to. The page that asked for it is carried in the sign-in's own state and
// restored only as a path of this console: anything else goes to "/". Sign-in hints only use aliases
// returned by GET /auth/providers or POST /auth/sso/discover. A guest link's alias is only a lookup input.
// Mirrored in web/admin/src/lib/signin.ts, which has no invitation links and no remembered return path.

// A sign-in callback's own parameters. Kept in a return path, a failed callback URL would come back after the
// next sign-in, and a reload there would run that callback again with a used state.
const CALLBACK_PARAMS = ["code", "state", "session_state", "iss", "error", "error_description", "error_uri", "kc_action", "kc_action_status"]

// safeReturnPath is raw when raw is a path on the console's own origin that starts with exactly one
// "/", without the sign-in callback's parameters, else "/".
export function safeReturnPath(raw: unknown): string {
  if (typeof raw !== "string" || !raw.startsWith("/") || raw.startsWith("//") || raw.startsWith("/\\")) return "/"
  try {
    const u = new URL(raw, window.location.origin)
    if (u.origin !== window.location.origin || u.pathname.startsWith("//")) return "/"
    // Rewritten only when one is there, so any other query string stays as it was.
    if (CALLBACK_PARAMS.some((p) => u.searchParams.has(p))) CALLBACK_PARAMS.forEach((p) => u.searchParams.delete(p))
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

// Reading during render must not consume the return path. Only the router effect takes it.
export function hasPendingReturnPath(): boolean {
  return pending !== "" && pending !== "/"
}

export function takeReturnPath(): string {
  const p = pending
  pending = ""
  return p
}

// One sign-in without interaction per tab (lib/auth.tsx). Kept in the tab's own storage and set before the redirect,
// so neither the provider's answer, nor a reload, nor a session that ends later in this tab starts another one.
const TRIED = "proxcloud.signinTried"

export function signinTried(): boolean {
  try {
    return sessionStorage.getItem(TRIED) !== null
  } catch {
    return true // storage blocked: no way to count the attempts, so none
  }
}

export function markSigninTried() {
  try {
    sessionStorage.setItem(TRIED, "1")
  } catch {
    // storage blocked: signinTried() says true already
  }
}

// Who signed in last in this browser: the account's id and the name to show, nothing that signs anybody in. It outlives
// the tab on purpose. Another site below the same domain can plant a cookie that signs the person in to somebody
// else's account; lib/auth-provider.tsx asks when the account is not the one of last time.
const LAST_ACCOUNT = "proxcloud.lastAccount"
export type Account = { sub: string; name: string }

export function lastAccount(): Account | null {
  try {
    const a = JSON.parse(localStorage.getItem(LAST_ACCOUNT) ?? "null") as Partial<Account> | null
    return typeof a?.sub === "string" && typeof a.name === "string" ? { sub: a.sub, name: a.name } : null
  } catch {
    return null // storage blocked, or not ours: as on the first sign-in
  }
}

export function rememberAccount(a: Account) {
  try {
    localStorage.setItem(LAST_ACCOUNT, JSON.stringify(a))
  } catch {
    // storage blocked: every sign-in is the first one
  }
}

// Where a planted sign-in cookie can lie: on the sign-in service's host or on a domain above it. No single domain is
// named: whether co.uk or example.net is a site of its own cannot be told from the names.
export function cookiePlaces(issuer: string): string {
  const host = new URL(issuer, window.location.origin).hostname
  return /^[\d.]+$|:|^[^.]+$/.test(host) ? host : `${host} and of the domains above it`
}
