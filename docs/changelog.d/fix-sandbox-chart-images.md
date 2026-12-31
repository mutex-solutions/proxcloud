### Fixed

- **Sandbox chart 0.3.3 has the sandbox runtime and proxy of this release.** A command run in a sandbox with `EXEC` no longer sees the
  sandbox's access token and the cluster's address. The proxy answers `431` to request headers above 64 KiB and closes a connection
  that has had no request for two minutes. The move to this chart restarts the `node-setup` pods, one sandbox machine at a time, and
  replaces the proxy's replicas, one at a time: a connection to a sandbox or a function that is still open about two minutes later is
  cut once. From a chart below 0.3.2 the agent-sandbox controller restarts too. Running sandboxes and functions stay. The upgrade plan
  says so. No platform release pins this chart yet.
