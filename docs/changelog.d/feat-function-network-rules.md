### Added

- **Functions: outbound rules per function, allow lists not offered yet** (#779, `internal/platform/project/cloud_function{,_egress,_deploy}.go`,
  `internal/cloud/function`, `internal/cloud/sandbox/network.go`, `internal/platform/mcp/tools_client.go`). A function
  takes `network {allowInternet, allowOut, denyOut}`, the rules and checks of a sandbox, as its own egress policy; the
  rules are part of its deployment, so a change is a new deployment (the same rules written another way are none) and
  a rollback brings them back. Rules that keep anything out are refused with the reason where the cluster refused a
  policy within the minute or refuses this one. A change of the rules of a function that has its policy is refused the
  same way where the cluster no longer takes the write (to the open internet too: the old deny would stay in force
  unseen); an update that leaves the rules alone goes on there. The deploy sync writes a missing policy under the
  function record's lock, so never over the rules of a deployment that started meanwhile, and a deployment built on a
  function another one has changed since answers `409`. A deny holds over the site-wide internet allow for functions,
  so `denyOut` rules need nothing more. An allow list (`allowInternet: false`) is not offered yet: it is taken only
  where the portal read on that cluster that the site-wide allow is gone (a 404), and refused where the allow is
  there, where the portal may not read it, and where the read fails, takes more than 10 seconds or answers anything
  else. No chart grants that read yet, so until sandbox chart 0.3.0 every allow list is refused. A rollback that lets a function reach more than before
  says so in its answer (`warning`), and each change of the rules is audited as `SET_NETWORK` (with `widened`). The
  MCP function tools take `network` (`{}` in `update_function` removes the rules).
