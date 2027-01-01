# Sandbox API

This reference covers the console's **session-authenticated project template API**, under the configured ProxCloud API prefix (normally `/api/v1`). The [Sandboxes guide](/docs/guides/sandboxes) describes the controls; [E2B API](/docs/api/e2b) describes external SDK/CLI use.

Every route below, **including GET**, requires a signed-in session and project cloud-resource management permission (`project:cloud_resource:manage`). The project in the URL is authoritative; headers, body fields and template IDs do not select a different project. No browser-side API-key minting or storage is required.

```text
/project/{pid}/sandbox-templates
```

Responses use the normal ProxCloud data envelope. References below describe its `data` value. Errors do not include registry credentials.

## Several sandbox locations

A project can have more than one sandbox service (`GET /project/{pid}/service`). **GET `/capabilities`** and **POST `/import`** then need to know which one: send its id as `x-service-id` or `?serviceId=`, or the answer is **400** with the ids to choose from. With one service there is nothing to send. Every other route runs where the template in its path is. Two locations can each have a template of one name: use the ID, or name the service. When you name one, only its templates are listed and found; any other answers **404**, and a service that is not one of the project's **400**.

The same goes for a new sandbox (`POST /project/{pid}/cloud`), a new API key (`POST /project/{pid}/sandbox-api-keys`) and a new [function](/docs/api/functions). A location that is switched off still counts as one: nothing is moved to another without a word.

## List and capabilities

- **GET** the root lists this project's safe template and named-snapshot records, of every location, of one sandbox service with `?serviceId=`, or without those of another location with `?location=` and the id of a compute service: ID, `serviceId` (the sandbox service it is on), primary name, aliases, kind/mode, runtime CPU/memory/GPU, readiness and build history. Internal pause/fork records and other projects are not returned.
- **GET `/capabilities`** returns:

```json
{
  "buildEnabled": true,
  "importEnabled": true,
  "trustedWorkerAvailable": true,
  "warmingEnabled": true,
  "snapshotCaptureEnabled": true,
  "savedLifecycleEnabled": false,
  "savedLifecycleReason": "Managed snapshot resume/fork is held at this location; retained state is unchanged. Contact the platform operator.",
  "runtime": { "cpu": 2, "memoryGiB": 2, "maxCpu": 8, "maxMemoryGiB": 28 },
  "build": { "cpu": 4, "memoryGiB": 16, "diskGiB": 80,
    "maxCpu": 12, "maxMemoryGiB": 48, "maxDiskGiB": 160, "maxConcurrent": 2 }
}
```

When `buildEnabled`, `importEnabled` or `snapshotCaptureEnabled` is false, the response includes `buildReason`, `importReason` or `snapshotCaptureReason`, respectively. Each has a `code` and a `message`. For example, `"importReason": {"code": "worker_unavailable", "message": "The import worker is not ready yet. Try again in a minute."}`. The same message appears on the Templates tab and in the API refusal.

- A disabled provider (`provider_disabled`) keeps its template history even after its cluster is gone.
- An unavailable import worker does not disable builds. Ask the operator to check the provider credential (`worker_credential`), permission to read the worker setting (`worker_permission`) or the worker image (`worker_config`).
- Builds and named snapshots need a valid template registry prefix (`build_registry`). Named snapshots and COPY need both storage keys. A missing secret key does not stop an otherwise configured RUN-only build.

Values are examples, not fixed platform limits. The console uses location defaults/limits and disables import or new builds when capabilities are unavailable. An enabled button does not bypass backend admission or reserve capacity.

## Import a digest

**POST `/import`** accepts:

```json
{
  "source": "registry.example.com/approved/agent@sha256:<64 lowercase hexadecimal characters>",
  "name": "my-agent",
  "cpuCount": 2,
  "memoryMB": 4096,
  "user": "app",
  "workdir": "/workspace",
  "startCmd": "python app.py",
  "readyCmd": "test -f /tmp/ready"
}
```

`user`, `workdir`, `startCmd` and `readyCmd` are optional. A private source may supply `registry: {username, password}` when allowed by the operator. Runtime memory is expressed in MiB (`memoryMB`); the console uses whole GiB and sends `GiB × 1024`.

The reference must be a supported immutable manifest digest from an operator-approved origin and exact repository; the example is not permission to import that host. The backend can substitute `{project}` in configured repository policies and defaults to disallowing anonymous import.

An accepted request returns **202** with `{templateID, buildID, status, aliases?, reused?}`. Poll the project's template list/build logs. Import may finish after its dialog is closed; the list of the project you imported into is refreshed then. Do not reuse the immutable primary name to change runtime settings.

Registry credentials are used for this request only. They are not stored and do not appear in responses, logs, errors or notifications.

## Aliases

**POST** or **DELETE `/{templateID}/aliases`** takes `{"aliases":["my-agent-stable"]}` and returns `{aliases:[primaryName,...extraNames]}`. The console changes one alias at a time with confirmation. Names have 1–63 lowercase letters, digits, dots, underscores or hyphens, beginning with a letter or digit. The canonical name is immutable; up to 19 additional names are allowed and must be unique within the project and location, without colliding with built-ins. Aliases are not tags.

## Prepare an image

**GET** or **POST `/{templateID}/prepare`** takes **no request body** and returns `{enabled,image,pool,pulled,total,ready,expiresAt?}`. POST requests temporary pre-pull intent; GET observes coverage. There must be a ready artifact and warming must be enabled by the location. Coverage is point-in-time and best-effort, never an SLA; `0/0` or expired/missing intent is not readiness.

## Build a new template

**POST `/builds`** starts from the selected managed sandbox provider's built-in `base`. Send `x-service-id` or `?serviceId=` even with a single service. It does not require a project template ID. Check `buildEnabled` and `baseBuildReason` on `/capabilities`: a missing pinned base prevents this route but does not prevent building from a ready project template.

**POST `/{baseTemplateID}/builds`** starts from a ready project template. Both routes accept:

```json
{
  "name": "my-agent-with-tools",
  "cpuCount": 1,
  "memoryMB": 2048,
  "steps": [{ "type": "RUN", "args": ["python -m pip install numpy"] }]
}
```

`startCmd` and `readyCmd` are optional. A RUN step's optional second argument names its user (`args:[command,user]`); the console's form uses the default RUN user. It allows at most 64 steps; the backend accepts at most 100. There is no console COPY/ENV/upload or arbitrary raw-base editor.

Managed builds use fixed `buildCpu: 1`, `buildMemoryGiB: 2`, `buildDiskGiB: 10`; omit these fields to use the defaults. Other installations can accept different builder sizes within their advertised limits. The server creates a **new template** with a distinct primary name. Runtime size and builder CPU/memory/disk are independent. It returns **202** `{templateID,buildID,status:"building"}`. Closing the dialog does not cancel accepted work.

If the parent changes after the server reserves the new template, the build returns `409` and the failed child keeps its name. Repeating the same POST returns a name conflict. Use a different name, or check and delete the failed child before retrying.

**Tiếng Việt:** Nếu mẫu gốc thay đổi sau khi máy chủ giữ chỗ cho mẫu mới, yêu cầu tạo bản dựng trả về `409`. Mẫu con bị lỗi vẫn giữ tên đã đặt. Gửi lại cùng yêu cầu POST sẽ báo trùng tên. Hãy dùng tên khác hoặc kiểm tra và xóa mẫu con bị lỗi trước khi thử lại.

## Build diagnostics and logs

**GET `/{templateID}/builds/{buildID}/logs?logsOffset=0`** returns `status`, optional `reason` and `step`, `logs`, optional `buildResources`, `diagnostics` and `nextLogsOffset`. The offset must be non-negative. Use the returned cursor for incremental API consumers; the console refreshes the bounded retained output from offset zero.

Safe diagnostics include phase state/reason/message, resource budgets, exit code/signal, warnings, archive timestamps, truncation, unavailable-output markers and a final failure tail. Responses never contain upload or import credentials. Output is plain text with ANSI/OSC controls stripped, not HTML.

The expanded panel polls active work and unfinished final-log capture; collapsing it stops polling. Older records and imported images can have no detailed archive. A failed latest build does not erase an older ready artifact.

## Delete and conflicts

**DELETE `/{templateID}`** removes the template/snapshot, aliases and build history. Running sandboxes are not killed; future starts can no longer resolve the removed template. If **any** build worker is still active, deletion returns **409** and is retryable after it finishes. Alias changes and new builds are also busy-gated.

There is **no build-cancel endpoint**. The Cancel buttons close dialogs only, and deletion is not a substitute cancellation operation.

## Existing runtime cloud API

Pause, resume, paused CONNECT/wake, fork and AutoPause/AutoResume are not offered: they return a fixed 403 and change nothing (a location that stores no snapshots answers 400 for `autoPause` first). The paused list shows `resumeAvailable:false` and a fixed `resumeUnavailableReason`. Capture/export remains separate (`snapshotCaptureEnabled`).

Runtime sandboxes remain ordinary `SANDBOX` cloud resources under `/project/{pid}`. Existing resource listing, creation, cloud deletion and action requests (`EXEC`, `GET_LOGS`, `SET_TIMEOUT`, `SET_NETWORK`) retain their own location, E2B, GPU and egress guards. Template controls do not replace or relax those gates. Use the [E2B API](/docs/api/e2b) for SDK access tokens and lifecycle operations.

### Outbound rules

A create (`POST /project/{pid}/cloud` with `type: "SANDBOX"`) takes an optional `network` block in `data`, and a running sandbox takes the same block through an action:

```json
{ "action": "SET_NETWORK", "data": { "network": { "allowInternet": false, "allowOut": ["203.0.113.10", "api.example.com"] } } }
```

| Field | Meaning |
|---|---|
| `allowInternet` | `false`: only `allowOut` is reachable. Omitted or `true`: the open internet, minus `denyOut`. |
| `allowOut` | IPv4 addresses, CIDRs or domains (`example.com`, `*.example.com`). With `allowInternet: false`: the only destinations. On the open internet: an address or CIDR inside a `denyOut` range stays reachable. |
| `denyOut` | IPv4 addresses or CIDRs, blocked on the open internet. |

The row returns the rules as `data.network` (`{allowInternet, allowOut, denyOut}`); it is absent when none were set. `SET_NETWORK` replaces all rules, requires `network` to be an object (`{}` is the open internet) and answers **400** without it. An unknown field in the block, more than 64 entries, an IPv6 address or a domain in `denyOut` answer **400**. So does a rule that could not be enforced as written: a `denyOut` entry together with `allowInternet: false`, or a domain in `allowOut` together with a `denyOut` list on the open internet. A disabled project answers **409**.

A domain rule opens the addresses its name resolved to. Name lookups answer for every name, so the rules do not stop data from leaving through DNS. Private address ranges are never reachable. See the [Sandboxes guide](/docs/guides/sandboxes).
