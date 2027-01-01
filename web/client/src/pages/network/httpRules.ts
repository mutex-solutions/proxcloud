// The ordered rules of an HTTP or HTTPS listener: what the API takes, checked before it is sent.

// As the API has it: a field that an action or a condition does not use is absent.
export interface HTTPRule {
  host?: string; path?: string; pathPrefix?: string
  action: "forward" | "redirect_https" | "fixed"
  pool?: string; status?: number
}
// The form of one rule. It keeps what was typed for a choice that is not active; ruleOf leaves that out.
export interface RuleDraft {
  host: string; match: "any" | "exact" | "prefix"; path: string
  action: HTTPRule["action"]; pool: string; status: number
}
// Where a rule stands: its listener and the HTTP pools of the load balancer.
export interface RuleTarget { pools: string[]; protocol: string; hasHTTPS: boolean }
export type RuleProblems = Partial<Record<"host" | "path" | "action" | "pool" | "status", string>>

export const MAX_RULES = 16
export const ANSWERS: Record<number, string> = { 200: "OK", 403: "Forbidden", 404: "NotFound", 503: "Maintenance" }

export const draftOf = (r?: HTTPRule): RuleDraft => ({
  host: r?.host ?? "",
  match: r?.path ? "exact" : r?.pathPrefix ? "prefix" : "any",
  path: r?.path || r?.pathPrefix || "",
  action: r?.action ?? "forward",
  pool: r?.pool ?? "",
  status: r?.status ?? 404,
})

export function ruleOf(d: RuleDraft): HTTPRule {
  const host = d.host.trim().toLowerCase()
  return {
    ...(host && { host }),
    ...(d.match === "exact" && { path: d.path }),
    ...(d.match === "prefix" && { pathPrefix: d.path }),
    action: d.action,
    ...(d.action === "forward" && { pool: d.pool }),
    ...(d.action === "fixed" && { status: d.status }),
  }
}

// What makes two rules the same condition: the second of them would never be reached.
export const conditionOf = (r: HTTPRule) => JSON.stringify([r.host?.toLowerCase() ?? "", r.path ?? "", r.pathPrefix ?? ""])

function hostProblem(host: string): string | undefined {
  if (host.length > 253) return "A host name has at most 253 characters."
  if (/^\d+(\.\d+){3}$/.test(host)) return "Enter a host name, not an IP address."
  // Checked as typed, before it is made lower case: some other letters turn into ASCII ones there.
  if (!host.split(".").every((label) => /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/i.test(label)))
    return "Enter one exact host name such as shop.example.org: letters, digits and inner hyphens, without a wildcard, a port or a dot at the end."
}

function pathProblem(path: string, prefix: boolean): string | undefined {
  if (!path.startsWith("/")) return "Enter a path that starts with /."
  if (path.length > 200) return "A path has at most 200 characters."
  if (!/^[A-Za-z0-9._~/-]*$/.test(path)) return "A path takes letters, digits and / . _ ~ - only, without a query."
  const segments = path.slice(1).split("/")
  if (segments.slice(0, -1).includes("")) return "A path has no empty part (//)."
  if (segments.some((s) => s === "." || s === "..")) return "A path has no . or .. part."
  if (prefix && path !== "/" && path.endsWith("/")) return "Leave out the / at the end: the prefix covers everything below it."
}

// others: the listener's other rules.
export function ruleProblems(d: RuleDraft, others: HTTPRule[], { pools, protocol, hasHTTPS }: RuleTarget): RuleProblems {
  const out: RuleProblems = {}
  const host = d.host.trim()
  if (host) out.host = hostProblem(host)
  else if (d.action === "redirect_https") out.host = "A redirect needs the host name it leads to."
  else if (d.match === "any") out.host = "Enter a host name, or choose a path condition."
  // As typed: a path with a space around it is refused, not taken for another path.
  if (d.match !== "any") out.path = pathProblem(d.path, d.match === "prefix")
  if (!out.host && !out.path && others.some((r) => conditionOf(r) === conditionOf(ruleOf(d))))
    out[host ? "host" : "path"] = "Another rule of this listener has the same condition."
  if (d.action === "forward" && !pools.includes(d.pool))
    out.pool = d.pool ? `Pool ${d.pool} is not an HTTP pool of this load balancer. Choose another.` : "Choose a pool."
  if (d.action === "redirect_https") {
    if (protocol !== "http") out.action = "Only an HTTP listener redirects to HTTPS."
    else if (!hasHTTPS) out.action = "A redirect needs an HTTPS listener on port 443 of this load balancer."
  }
  if (d.action === "fixed" && !(d.status in ANSWERS)) out.status = "Choose one of the answers."
  for (const k of Object.keys(out) as (keyof RuleProblems)[]) if (!out[k]) delete out[k]
  return out
}

export const conditionText = (r: HTTPRule) =>
  [r.host && `host is ${r.host}`, r.path && `path is ${r.path}`, r.pathPrefix && `path is ${r.pathPrefix} or below`].filter(Boolean).join(" and ")

export function actionText(r: HTTPRule): string {
  if (r.action === "forward") return `forward to pool ${r.pool}`
  if (r.action === "redirect_https") return `redirect (308) to https://${r.host} with the same path and query`
  return `answer ${r.status} ${ANSWERS[r.status ?? 0] ?? ""}`.trim()
}
