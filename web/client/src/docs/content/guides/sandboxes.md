# Sandboxes

**Platform → Sandboxes** provides short-lived, isolated environments for running code. Your operator chooses the available templates, GPU models, runtime limits and network policy. If sandboxes are not enabled for the project, ask the operator to attach a sandbox location.

A sandbox is not a persistent server: deleting it or reaching its time limit removes its files unless you separately saved them through an offered named filesystem snapshot/export. Pause, resume, fork and AutoPause/AutoResume are not offered; do not rely on them for persistence.

## Start and use a sandbox

Select **New sandbox**, choose an offered template, set runtime vCPU, memory and a time limit, and select **Start sandbox**. GPU templates retain their configured GPU; choose a CPU-only template for a CPU-only workload. The server checks current availability and project limits; an enabled control is not a reservation.

### Disk space

A sandbox can write up to **10 GiB**, in files and output together. The template's own image does not count. Package installs and builds fit; for larger data, stream it from object storage instead of copying it in.

A sandbox that writes more is stopped and its files are lost. The list then shows it as **Ended**, with the reason, for about 10 minutes, and charging stops at that moment. Start a new one; it cannot be restarted or extended. Through the E2B API the same sandbox answers **404** with the reason. Sandboxes that were already running when your operator installed this release keep running without the limit until they end.

### When the machine restarts

A sandbox is never restarted. If its machine restarts or fails, if its main process ends or if it runs out of memory, the sandbox ends and its files are lost. The list shows it as **Ended** with the reason, and charging stops when the loss is noticed. If the machine fails and stays away, that takes about five to six minutes, and these minutes are charged. Start a new one, and keep results you need outside the sandbox.

### Outbound traffic

**Outbound traffic** in the same dialog decides what the sandbox may reach:

- **Open internet** (the default): everything public.
- **Only the destinations I list**: one per line, an IPv4 address, a CIDR, or a domain (`example.com`, or `*.example.com` for one label below it). Up to 63 entries.
- **No internet**: nothing outside.

The list shows the choice in the **Outbound** column. On a running sandbox, **Outbound rules** in the row menu shows what is in force and replaces it. The replacement applies to new connections.

Know the limits before you rely on these rules:

- A domain entry opens the **addresses** its name resolved to, not the name. Another site served from the same address is reachable too.
- Name lookups answer for every name in all three modes. The rules do not stop data from leaving through DNS.
- IPv4 only. Private address ranges are never reachable, whatever the list says.
- A deny list on the open internet (`denyOut`) is set through the API; the console shows it and keeps it while the mode stays **Open internet**.

On a running sandbox, **Run command** shows output and the exit code. **Logs** retrieves recent output. The row menu also offers the outbound rules, timeout extension and deletion. These controls keep the location's existing E2B, GPU and egress restrictions; changing template build settings does not change those restrictions.

## Project templates

The **Templates** tab appears where the location offers the E2B-compatible API. It lists this project's templates, imported digests and named snapshots. An older successful artifact can remain ready even when the latest build failed.

A named snapshot holds the files that changed since the sandbox started, up to **20 GiB** unpacked. A sparse file counts with its full size. A larger capture is refused, and the sandbox keeps running: delete files and take the snapshot again.

When you take a named snapshot again, a new sandbox waits up to 60 seconds for the replacement. It can then start from the previous ready image. If no image is ready yet, retry the create after `503`, not the capture.

**Tiếng Việt:** Khi bạn tạo lại bản chụp cùng tên, sandbox mới chờ tối đa 60 giây rồi có thể khởi động từ ảnh đã sẵn sàng trước đó. Nếu chưa có ảnh nào sẵn sàng và nhận được `503`, hãy thử tạo lại sandbox, không cần chụp lại.

All template console operations use your signed-in session and require **project cloud-resource management permission**, including reads. You do **not** need to create or store a sandbox API key in the browser. Changing projects closes open template dialogs and clears unfinished forms and registry credentials.

### Import an image digest

1. Select **Import image digest**.
2. Enter a `repository@sha256:<64 lowercase hexadecimal characters>` from an **operator-approved registry** and choose a new template name. Use a linux/amd64 manifest digest, not a tag, URL or multi-platform index.
3. Set **Runtime vCPU** and **Runtime memory (GiB)** within the fetched location limits. These size future sandboxes, not the trusted import worker.
4. Optionally set a named user, an absolute working directory, a start command or a ready command. Blank settings inherit the image's supported defaults; numeric UID or `USER:GROUP` overrides are not supported here.
5. If the approved source requires your pull credential, enable **Private registry** and supply a username and password. The server decides whether that source and credential mode are permitted. Valid reference syntax does not authorize an origin or repository.
6. Select **Import image**. An accepted operation appears in the project's list while verification completes. A first import can transfer image layers; import does not run customer RUN steps or promise zero transfer.

The operator's source policy is an exact origin/repository allow-list and can substitute the current project in approved repository names. It is not permission to import any image under a registry host or namespace. Anonymous access is not enabled by default; ask the operator which credential mode is allowed.

Credentials exist only in the open form and the in-flight request. They are not saved in the browser, in template records, notifications or logs. They are cleared on close, Cancel, success or project switch. Do not place secrets in image references or commands: commands and their output may be retained in history.

**Cancel** and the close button close the dialog; they do not stop an accepted import. If the response arrives later, the captured project's template list is refreshed even when you have closed the dialog or changed projects.

### Names, aliases and tags

Names contain 1–63 lowercase letters, digits, dots, underscores or hyphens, beginning with a letter or digit. Names and aliases must be unique within the project and must not collide with a built-in template name.

**Manage aliases** adds or removes an individual alternate name after confirmation. A template has one immutable primary name and up to 19 additional aliases. The primary name cannot be renamed or removed here. Aliases select a template; build tags select a version of its artifact. Removing an alias is not deleting a template or an artifact still in use. **Copy name** copies the primary SDK name.

### Prepare an image

**Prepare → Prepare image** requests a temporary image pre-pull on the eligible runtime pool when the operator enables warming. The dialog reports the image, pool, expiry and **Coverage: N/M nodes**. It refreshes while open and the intent remains active.

Coverage is a point-in-time observation, **not a startup latency guarantee or SLA**. Disabled preparation, stale or expired intent, no ready artifact, unavailable data and zero eligible nodes are shown explicitly. `0/0` is not ready coverage. Node replacement and image garbage collection can make the next start cold again.

### Build with independent budgets

On a managed platform, choose your sandbox location, then **Templates → Build**. This works even if the project has no templates. The first build uses that location's built-in `base`. If it is missing, ask the operator to add the pinned base. The project needs both sandboxes and the paired registry in this location, but does not need a bucket or a previous import.

Enter a new name, for example `my-tools`, and add a RUN command such as `echo ready > /opt/build-marker`. Choose **Start build**. Open **Builds and logs** to follow it. Once it is ready, start a sandbox by the new name and run `cat /opt/build-marker`. Never put credentials in commands or output: both can appear in the logs.

Managed builds share one worker slot per installation. A build gets 1 vCPU, 2 GiB memory and 10 GiB temporary disk for up to 30 minutes. If busy, retry later. Compute usage starts with the first running build container, not while waiting for a node. Images use project registry quota. After deletion, retained images still count against quota but are not billed when no template refers to them. COPY, file uploads and named snapshots are not enabled by this feature.

From a ready project template, choose **New build**, enter a **new template name**, and add ordered **RUN command** steps. The base name and aliases cannot be reused. The server selects the ready base artifact; the console does not accept a raw base-image editor, COPY uploads or ENV steps.

On installations with adjustable builders, set runtime size separately from **Builder vCPU**, **Builder memory (GiB)** and **Builder disk (GiB)**. Defaults, maximums and concurrency limits come from the location. The disk budget covers compressed base data, the expanded filesystem and output together. The console supports up to 64 RUN steps; the backend contract permits at most 100. Use the SDK/CLI for advanced recipes supported by your location.

Closing or cancelling this dialog does not stop an accepted build. There is no console worker-cancellation endpoint or button.

### Inspect progress and failures

**Builds and logs** lists build tags, source/image, runtime startup commands and independent builder resources. Expand **Diagnostics and logs** for retained logs and available phase states, resource budgets, exit codes, signals, reasons and the final failure tail. Active work and unfinished final-archive capture refresh while expanded; collapsing the panel stops its polling.

Truncated or unavailable output is marked explicitly, not treated as an empty successful log. Output is rendered as plain text with terminal ANSI/OSC controls stripped; HTML-like output is not executed. Old records and imported images may have no detailed phase archive.

A template is busy while **any** recorded build is active, not just its newest build. Alias changes and new builds are then disabled. **Delete** removes the template/snapshot, aliases and build records; new sandboxes cannot start from it, while running sandboxes keep running. An active-worker conflict returns a retryable error and leaves the confirmation dialog open. Retry after the worker finishes. A worker that was lost is given up about 31 minutes after its start, and Delete works then. Delete is not a cancellation mechanism.

## E2B SDK and CLI

Use **API keys** only for external SDK/CLI clients. Copy the key once and use the exact E2B domain shown by your location. Keep credentials outside source control and respect the operator's VPN/network restrictions. The browser template controls do not need that key.

A key works in **one sandbox location**: the one the page showed when you made it. Its sandboxes, templates and snapshots are there, and the other locations of your project do not see them. If your operator switches that location off, a new sandbox with the key is refused with **503**. It is never started in another location: make a key there.

```bash
export E2B_DOMAIN=<domain shown on the API keys tab>
export E2B_API_KEY=<your project key>
```

```python
from e2b import Sandbox

sandbox = Sandbox.create("my-template")
print(sandbox.commands.run("echo hello").stdout)
sandbox.kill()
```

For compatibility and request details, see the [E2B API](/docs/api/e2b) and the session-authenticated [Sandbox API](/docs/api/sandboxes). Large cold images may require preparation and a longer SDK request timeout; runtime TTL is separate and starts when the sandbox is ready. Do not expose a private API or registry publicly to work around network access.

## Billing and limits

Runtime sandboxes are metered by runtime vCPU, memory and GPU while running. **Template builds use their independent builder resource budget for build usage**, not the future sandbox's runtime size. Stored snapshots and paused filesystem storage are separate from running compute. Actual prices, storage charging and duration rules are chosen by your operator's price plan; see [Metering and billing](/docs/concepts/billing-and-metering).

The location and project also enforce runtime size, time limit, concurrent workers, GPU availability and other quotas. The console displays fetched capabilities for guidance; backend admission remains authoritative.
