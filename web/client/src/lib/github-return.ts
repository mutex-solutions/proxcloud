// GitHub's OAuth parameters are not a console OIDC response. Take them once,
// before either router initializes. No local storage, query cache or logging.
type Return = { code: string; state: string; approval: boolean; denied: boolean }
let pending: Return | undefined
if (window.location.pathname === "/github/callback") {
  const q = new URLSearchParams(window.location.search)
  pending = { code: q.get("code") ?? "", state: q.get("state") ?? "", approval: q.get("setup_action") === "request", denied: q.has("error") }
  window.history.replaceState(null, "", "/github/callback")
}
export function takeGitHubReturn() {
  const once = pending
  pending = undefined
  return once
}
