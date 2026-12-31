### Fixed

- **Build contexts:** the shares of uploads that run at the same time are kept in the database, so the project's 10 GiB and its
  16 uploads at once hold over all API replicas. An upload that has not ended after two hours is cut off.
- **S3 keys:** two rotations of the same key at once on Ceph RGW could leave a working key that the portal did not show.
  Now one change of a key runs at a time and another one gets a 409. A rotation removes every other key of its user, so
  the next rotation also clears a key left over from before.
- **MCP gateway:** `/health` in a sandbox no longer says why a server failed to start. The cause is in the gateway's log,
  and `mcp-gateway --config` still prints it. Sandboxes get this with the next `mcp-gateway` template.
- **Snapshots:** when a named snapshot is taken again and fails, its reason is a plain message. It could name internal
  parts of the cluster or the object store. The full cause is in the API log.
- **Suspended projects:** a project that is suspended or being deleted no longer gets a new member sandbox API key, an
  uploaded certificate or a warmed template image (409). A location that is switched off warms no new image either.
- **Helm chart:** `api.jobs.schedulerEnabled` and `api.jobs.debugTriggers` given as the text `"false"` counted as on. They
  are off now, and any value but `true` or `false` is refused.
- **Billing:** a billing profile, transaction or card of another organization is answered exactly like one that does not
  exist, also as the target of a project's change of billing profile (now 404, before 403).
