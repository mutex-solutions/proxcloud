### Fixed

- **Helm chart: the portal's own pods run with fewer rights.** The API, the two consoles and the two set-up jobs no longer get a Kubernetes service account token, run under the default seccomp profile and cannot gain privileges. All but the consoles also drop every Linux capability. No value changes; the update replaces these pods as every update does.
- **Sandbox templates:** `POST /templates/{id}/prepare` now has the checks of a new sandbox: a project that is suspended or disabled gets the same refusal, and its templates are no longer put on the sandbox nodes again after a build. Reading the state of the preparation still works.
- **Template updates:** **Check now** (`?refresh=1`) needs `admin:service:manage`, and the console shows the button only to roles that have it. The state of the GitHub token is asked for at most once a minute, not at every page load. A new token is checked at once.
- **Serverless functions:** a `FUNCTION_INTERNAL_SOURCES` that is set but holds no address range now turns function hosts off, as one that does not parse does. Before, sandbox-proxy started without the list.
- **Admin API:** with no client id configured for its bearer tokens, a token that names no client is refused. Signed requests are not affected.
- **New VM and Kubernetes node templates** no longer carry the random seed, the systemd credential secret and the login records of the machine they were built on. Rebuild or import templates again to get this; servers that run are not touched.
- **Installer:** the Kamaji controller, the local registry and the busybox image on the sandbox nodes are named by digest. At the next run the Kamaji controller, the local registry and the `node-setup` and `sandbox-telemetry` pods restart once. The registry logins of the image copies are no longer visible in the process list.
- `deploy/scripts/kc-add-proxcloud-pg-redirects.sh` works again: it stopped with a `jq` error before it changed a client. It also no longer shows the admin password and token in the process list.
- **Sandbox chart 0.3.3** (not pinned by a release yet): its pod policies refuse tenant and build pods that tolerate the taint of the system nodes.
