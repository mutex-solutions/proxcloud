### Fixed

- **False permanent visibility warning on the documented Proxmox grants.** The PVE incident observer asked the
  portal token for `Sys.Audit` on `/access`, which docs/proxmox-permissions.md never grants, so on a site set up as
  documented it opened a `VISIBILITY_WARNING` (reason `visibility_untrusted`, evidence `MALFORMED`) that never
  closed (seen on a site on 2026-12-01). The observer now proves node visibility with what the documented grants
  give: the token's own `Sys.Audit` on `/` (for `/cluster/status`) and on `/nodes/<node>` for every cluster member,
  which also catches a `NoAccess` row on one node. A privilege the token really lacks is now evidence
  `VISIBILITY_UNTRUSTED`, not `MALFORMED`; Test connection names a missing `Sys.Audit` on `/` or `/nodes`
  (`privileges:/`, `privileges:/nodes`). An open warning of this kind closes like any other, after two healthy
  observations 60 seconds apart (not verified on a site).
