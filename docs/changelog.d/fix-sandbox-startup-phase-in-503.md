### Fixed

- **Sandboxes: a create that does not start in time says where it stopped** (#683, refs #665,
  `internal/platform/project/cloud_sandbox.go`). The native create (the API, the customer console, the MCP tool
  `create_sandbox`) answered 503 "sandbox operation did not finish before its deadline" for every startup that ran out
  of time, so a sandbox that found no node looked the same as one that was pulling its image. The 503 now names the
  phase and its fixed reason, for example `sandbox startup scheduling: waiting for a schedulable node; check size, GPU
  and pool capacity`; the reasons never carry a Kubernetes message. A 503 after about 120 s is the default budget for
  finding a node (`config.sandbox.startup.schedulingSeconds`): the sandbox machines had no room for the size asked.
  A start that cannot succeed (a container that exits, for example) gets the same 503 at once. The status is
  unchanged, and a sandbox that disappears while it starts still answers 404 on the native create. The failed sandbox
  is deleted before the answer, as before, so the logs some reasons point at cannot be read. That delete is one
  attempt, as before: when it cannot reach the cluster the sandbox stays in the list until it is deleted or ends, and
  it is billed if it becomes ready. A sandbox that never became ready is not billed. The SDK-compatible create already
  named the phase and is unchanged. Unit test `TestSandboxHTTPError`; not run on a lab.
- **Sandboxes: a create that names no template says so** (#683, refs #665,
  `internal/platform/project/registry_runtime_pins.go`). It answered 400 "template not usable"; the message now adds
  that a template name of 1 to 128 characters is required. Same status. The SDK-compatible create answers
  `templateID is required` for an empty name as before, and gets the new sentence for a name longer than 128
  characters.
- **The MCP sandbox tools and the guide say what the API does** (#683, refs #665,
  `internal/platform/mcp/tools_client.go`, `docs/managed-sandbox.md`,
  `web/client/src/docs/content/api/sandboxes.md`). No behaviour changes.
  - `create_sandbox` told the caller to poll `list_sandboxes` until the sandbox is `RUNNING`, and the native API table
    said the create answers a `PENDING` row. The create waits until the sandbox is Ready; both say so now, with the 503
    above.
  - `exec_in_sandbox` and the `EXEC` row say what the 504 at the timeout means: the command is not stopped at the
    timeout, and output read so far is not returned.
  - A sandbox's ports are public by default: `allowPublicTraffic` defaults to true, whoever knows the host name
    `<port>-<id>.<domain>` reaches the ports the sandbox listens on, and `get_sandbox_access` returns a
    `trafficAccessToken` only for a sandbox created with `false`. The tool listed the field with no words and the
    create row of the guide did not list it.
  - `autoPause` answers 400 where the location stores no snapshots, before the fixed 403 of the held lifecycle; the
    tool and the console's API page named the 403 only.
  - The guide says that `cpu` is a limit on CPU time and that `nproc` in a sandbox need not equal it.
