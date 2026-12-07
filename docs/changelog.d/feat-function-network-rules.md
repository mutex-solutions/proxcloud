### Added

- **Functions: outbound rules per function** (#779, `internal/platform/project/cloud_function{,_egress,_deploy}.go`,
  `internal/cloud/function`, `internal/cloud/sandbox/network.go`, `internal/platform/mcp/tools_client.go`). A
  function takes `network {allowInternet, allowOut, denyOut}`, the rules and checks of a sandbox, as its own egress
  policy; the rules are part of its deployment, so a change is a new deployment and a rollback brings them back.
  Rules that keep anything out are taken only where the portal read on that cluster that the site-wide internet
  allow for functions is gone (a 404): refused with the reason where the cluster refused a policy within the minute
  or refuses this one, where the allow is there, where the portal may not read it, and where the read fails or
  takes more than 10 seconds. No chart grants that read yet, so until sandbox chart 0.3.0 only rules that keep
  nothing out are taken. A rollback that lets a function reach more than before says so in its answer
  (`warning`), and each change of the rules is audited as `SET_NETWORK` (with `widened`). The MCP function tools
  take `network`.
