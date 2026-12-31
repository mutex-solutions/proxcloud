// Capture the GitHub parameters before the router or OIDC initializes. The access token is short-lived, so the
// session has often ended by the time GitHub sends the operator back, and the sign-in that follows loads the page
// again. The tab's own storage carries the return over it until the page takes it, once. The server accepts the
// state only once and only from the operator who started.
const KEY = "proxcloud.githubBuildsReturn"
type Return = { installation: string; code: string; state: string }

if (window.location.pathname === "/github/builds/callback") {
  const q = new URLSearchParams(window.location.search)
  const result: Return = { installation: q.get("installation") ?? "", code: q.get("code") ?? "", state: q.get("state") ?? "" }
  try {
    sessionStorage.setItem(KEY, JSON.stringify(result))
  } catch {
    // storage blocked: no session can be kept in this tab either
  }
  const location = q.get("location")
  window.history.replaceState(null, "", location ? `/platform?${new URLSearchParams({ location })}` : "/platform")
}

export function takeGitHubBuildsReturn(): Return | undefined {
  try {
    const result = sessionStorage.getItem(KEY)
    sessionStorage.removeItem(KEY)
    return result ? (JSON.parse(result) as Return) : undefined
  } catch {
    return undefined
  }
}

export const githubBuildsAppsPath = "/admin/integrations/type/GitHubApp"
export const githubBuildsManifestPath = (id: string) => `/admin/platform/installations/${encodeURIComponent(id)}/github-builds/manifest`
