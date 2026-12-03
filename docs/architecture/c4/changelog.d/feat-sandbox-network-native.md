## 2026-11-30: a sandbox's outbound rules in the native API and the console (sandbox runtime, no new element)

**What changed:** no component, container or relation. One action more on an existing route, one field more on a
row, and one narrower rule in the policy the portal already writes.

- `sandbox.Network` (`internal/cloud/sandbox/network.go`) takes the native switch `allowInternet`; `NetworkFromData`
  decodes the block of a native create and of the action strictly (an unknown field is refused, and so is a rule
  `BuildEgressPolicy` would store and not render: a deny beside the allow-list mode, a domain beside a deny list);
  the stored form
  (the `proxcloud.io/network` annotation) is the SDK's, so every reader sees one shape; `View` is the row's read.
- `BuildEgressPolicy`: the rule that opens `dnsServers` for an allow list with a domain carries `toPorts` 53, UDP
  and TCP (`testdata/egress-allowlist-domain.golden.json` moved by that alone).
- Action `SET_NETWORK` on `POST /project/{id}/cloud/{resourceId}/action` (`sandboxAction`,
  `internal/platform/project/cloud_sandbox.go`), on the existing relation "Portal API to the sandbox cluster"
  (`Service.SetNetwork`, which the E2B route already used). Same permission, same refusal for a DISABLED project.
- Console: the **Outbound traffic** block, the **Outbound** column and the **Outbound rules** dialog of
  `web/client/src/pages/platform/SandboxesPage.tsx`. MCP: the `network` field of `create_sandbox`.
- Tests: `TestAllowListResolversArePort53Only`, `TestEgressPolicyGolden`, `TestNativeNetworkBlock`,
  `TestNativeNetworkOnCreateAndReplace`, `TestNativeAndSDKCreateRenderTheSamePolicy`, integration
  `TestSandboxSetNetworkAction`, `web/client/e2e/sandbox-outbound.spec.ts`.
- `docs/managed-sandbox.md` section 3.1, the console's Sandboxes guide and Sandbox API page.

**Why:** #568, plan v0.14.0, FW7 (egress filtering, the sandbox form). The rules could be set by SDK callers only; a
console user could neither ask for "no internet" nor see what a sandbox may reach. The port limit closes a door the
independent check found: an allow list that names one domain also opened the resolver's address on every port.

**Diagrams updated:** none; no element of C1 to C3 moves.
