// GitHub's OAuth parameters are not a console OIDC response. Take them once,
// before either router initializes. No local storage, query cache or logging.
type Return = { code: string; state: string; approval: boolean; denied: boolean }
let pending: Return | undefined
if (window.location.pathname === "/github/callback") {
  const q = new URLSearchParams(window.location.search)
  pending = { code: q.get("code") ?? "", state: q.get("state") ?? "", approval: q.get("setup_action") === "request", denied: q.has("error") }
  window.history.replaceState(null, "", "/github/callback")
}

// React can render more than once before committing. Only the authenticated
// effect may consume the return; rendering gets no code or state.
export function gitHubReturnStatus(): "approval" | "missing" | "ready" {
  if (!pending || pending.denied) return "missing"
  if (pending.approval && !pending.code) return "approval"
  return pending.code && pending.state ? "ready" : "missing"
}

export function takeGitHubReturn() {
  const once = pending
  pending = undefined
  return once
}
