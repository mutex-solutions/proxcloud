### Upgrade notes

- **A timed-out sandbox command is killed only on nodes whose sandbox runtime has the new mode** (#674, refs #665,
  `cmd/sandbox-init/exec.go`, `internal/cloud/sandbox/service.go`). The kill is done by `sandbox-init -exec`, which is
  part of the image `proxcloud-sandbox-runtime` that `node-setup` copies to every sandbox node. It takes effect on a
  node once that image is built from a release that contains this change. On the installer path that is
  `sandbox.runtime_image` of stage 55 (`installer/playbooks/55-sandbox-cluster.yml`; its default is
  `<images.registry>/proxcloud-sandbox-runtime:<release>`, so `make upgrade` to such a release rolls it; a site that set
  the image itself moves it). On a sandbox cluster built from the chart `proxcloud-sandbox` it is the value
  `images.runtime` (`deploy/charts/proxcloud-sandbox/values.yaml`), which chart 0.2.2 pins by digest to an older build
  and this change does not move: set it to a newer image, or take a chart version that pins one. Until then nothing
  changes on that node: the portal asks each sandbox once, with `sandbox-init -ready -exec`, whether its runtime has the
  mode, a question every runtime answers without side effects, and where it has not, a command runs once, as before, and
  is not killed at its timeout. A sandbox keeps the answer until it ends, so the kill starts with the sandboxes that run
  their first command after their node has the newer runtime. If the runtime is rolled back under running sandboxes, the
  next `EXEC` in each sandbox that had the mode answers 503 once without running anything, and from the one after that
  its commands run as before and are not killed.

### Fixed

- **Sandboxes: a command that reaches its exec timeout is killed** (#674, refs #665, `cmd/sandbox-init/exec.go`,
  `internal/sandboxenv/exec.go`, `internal/cloud/sandbox/service.go`, `internal/platform/project/cloud_sandbox.go`;
  [managed-sandbox.md](docs/managed-sandbox.md#31-the-native-api)). `EXEC` answered 504 at the timeout and the command
  went on running in the sandbox: the exec API of Kubernetes ends a call without ending its process, so `sleep 20; echo
  late > /tmp/late` with a 2 s timeout still wrote the file. Where the sandbox's runtime has the mode (upgrade note
  above), the command now runs under `sandbox-init -exec <timeout>`, which at the timeout kills the command's process
  group, and the 504 carries what the command wrote until then as `errors.details: {stdout, stderr, truncated}`. A
  command that cannot be started is a 400 as before. Two limits: a process that left the group (`setsid`, `setpgid`, for
  example a command under `timeout` in a shell line) is not killed, and a command that itself exits 124 at the very
  limit reads as killed. Unit tests cover the kill of a child of the command, the question to the runtime and the 504
  body; not verified on a cluster.
- **Sandboxes: a create that does not start in time says where it stopped** (#674, refs #665,
  `internal/platform/project/cloud_sandbox.go`). The native create (the console, the MCP `create_sandbox` tool) answered
  503 "sandbox operation did not finish before its deadline" for every startup that ran out of time. It now names the
  phase and its fixed reason, as the E2B-compatible create already did, for example `sandbox startup scheduling: waiting
  for a schedulable node; check size, GPU and pool capacity`. A 503 after about 120 s is the default budget for finding
  a node (`config.sandbox.startup.schedulingSeconds`). The failed sandbox is removed as before and was never billed.
- **Sandboxes: a create that names no template says so** (#674, refs #665,
  `internal/platform/project/registry_runtime_pins.go`). It answered 400 "template not usable"; the message now adds
  that a template name of 1 to 128 characters is required.
- **The MCP `create_sandbox` tool says that a sandbox's ports are public by default** (#674, refs #665,
  `internal/platform/mcp/tools_client.go`, `docs/managed-sandbox.md`). `allowPublicTraffic` defaults to true, as in E2B:
  whoever knows the host name `<port>-<id>.<domain>` reaches the ports, and `get_sandbox_access` returns a
  `trafficAccessToken` only for a sandbox created with `false`. Nothing changed in the code; the description and the
  native API table did not say it. The description also says that `autoPause` answers 400 before the fixed 403 where a
  location stores no snapshots.

### Changed

- **Sandboxes: an explicit 0 for a create's size or timeout is refused** (#674, refs #665,
  `internal/cloud/sandbox/spec.go`). `cpu: 0`, `memoryGiB: 0` and `timeoutSeconds: 0` on the native create were read as
  "not given": the sandbox started with the template's size and the default timeout of an hour, while `SET_TIMEOUT`
  refused the same 0. They now answer 400; a field left out takes the default as before. The E2B-compatible create is
  unchanged.
- **Sandboxes: `GET_LOGS` refuses more than 2000 `tailLines`** (#674, refs #665,
  `internal/platform/project/cloud_sandbox.go`). A larger number was silently cut to the documented maximum; it now
  answers 400.
- **Sandboxes: the docs say what `nproc` shows in a sandbox** (#674, refs #665, `docs/managed-sandbox.md`). A sandbox's
  `cpu` is a limit on CPU time and `node-setup` sets no CPU count for runsc, so `nproc` inside shows runsc's default,
  which need not equal `cpu` (2 for `cpu: 1` by the default of the pinned runsc 20261116.0). No product code. Read from
  runsc's source, not verified on a lab.
