### Added

- **A sandbox's outbound rules from the console and the native API** (#568, plan v0.14.0, FW7;
  [managed-sandbox.md](docs/managed-sandbox.md#31-the-native-api)). The engine existed and only the E2B-compatible
  API reached it. Now the native create takes `network {allowInternet, allowOut, denyOut}`
  (`allowInternet: false` is "only what `allowOut` names"), the new action `SET_NETWORK` replaces the rules of a
  running sandbox, and the row shows them as `data.network`. The console's **New sandbox** dialog has an
  **Outbound traffic** block (open internet, an allow list, no internet), the list an **Outbound** column, and the row
  menu **Outbound rules**. The MCP `create_sandbox` tool describes the block. For the same rules the native create
  and the SDK create render the same policy. A sandbox created without the block is unchanged: the open internet.
  The native block refuses a rule the policy cannot carry, so the row never shows a rule that is not in force: a
  `denyOut` entry beside `allowInternet: false`, and a domain in `allowOut` beside a `denyOut` list on the open
  internet. The E2B-compatible API takes both as before.
  The console and the docs say what the rules do not do: a domain rule opens addresses, and DNS answers every name,
  so an allow list is no proof against data leaving through DNS.

### Changed

- **A sandbox's allow list by domain no longer opens its resolvers on every port** (#568, plan v0.14.0, FW7). With a
  domain in `allowOut` the sandbox may ask the `dnsServers` (default `8.8.8.8`) directly; the policy opened those
  addresses whole, so `8.8.8.8:443` was reachable behind an allow list. The rule now carries port 53, UDP and TCP,
  and nothing else. This holds for the SDK path and the native path. A sandbox that is already running keeps the
  policy it has until its rules are set again (`PUT /sandboxes/{id}/network`, `SET_NETWORK`), it is resumed from a
  pause, or it is created anew.
- **The native sandbox create refuses a `network` block it does not fully understand** (#568, plan v0.14.0, FW7). A field
  it does not know (a misspelt `allowInternet`, an SDK-only field) was ignored and the sandbox started with the open
  internet; it now answers 400. So do two shapes the native create took before and did not enforce as written: a
  `denyOut` entry beside a deny of everything (`0.0.0.0/0`, or `allowInternet: false`), which was stored and never
  in force, and a domain in `allowOut` beside a `denyOut` list on the open internet, which did not lift the deny.
  A create without `network`, or with any other `allowOut`, `denyOut` and `dnsServers` as before, is unchanged. The
  E2B-compatible API is unchanged.
