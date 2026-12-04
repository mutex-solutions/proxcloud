### Fixed

- **An MCP call and a resource list are no longer counted as writes** (#678, refs #662, `internal/server/limits.go`,
  `pkg/auth/clientkey.go`, `docs/configuration.md`, `docs/api.md`, `docs/architecture.md`). The write rate limit
  counted every `POST` of an identified principal. A call of `/mcp` is a `POST`, so a tool that only reads took a
  request of the caller's bucket, and a tool that writes took two: the call, and the API request the MCP endpoint
  runs for it. The resource list behind every `list_*` tool (`POST /api/v1/project/{id}/resource`) is a `POST` too. A
  client that followed a rollout through the tools in a tight loop was answered `429` although it wrote nothing. The
  limit no longer counts a call of `/mcp` itself, nor the resource list. The request a tool runs passes the limit as
  before, for the same principal as the same request sent to the API: a tool that writes takes one request of the
  bucket. A read that is an action (`POST .../cloud/{resourceId}/action`: a list of backups, a kubeconfig) is still
  counted. Nothing changes for an admin key, whose call of `/mcp` was never counted, and no request that passed
  before is refused now. *Test.* `TestMCPCallsAreNotCountedAsWrites` (the two routes, and paths that only look like
  them), `TestMCPToolCallsPassTheWriteLimit` (every tool of both toolsets called twice through `/mcp` with a bucket of
  one, as a customer's token and as an admin key: a tool that writes is answered `429` the second time, a tool that
  reads never). Not checked on a lab.
- **The write limit's `429` says how many seconds to wait** (#678, the commit is from #672, refs #662,
  `internal/server/limits.go`, `docs/configuration.md`). The seconds of `Retry-After` are now in the message too
  ("Too many requests: slow down and try again in 3 s"): an MCP tool call passes on the text of an answer and not
  its headers. The status and the header are unchanged.
