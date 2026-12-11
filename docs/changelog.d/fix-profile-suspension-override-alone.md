### Upgrade notes

- **A billing profile's own suspension policy now applies while the platform policy is off** (#914, refs #891,
  `internal/platform/billing/suspension_job.go`). This concerns a site whose platform suspension policy (System →
  Billing configuration → Settings → Automatic suspension) is off and that has billing profiles whose own policy is
  switched on: the **Automatic suspension override** card of the profile, with **Override the platform suspension
  configuration** and **Automatic suspension enabled** on. At the first `autoSuspensionJob` pass after the upgrade
  (every 30 minutes) each such `ACTIVE` profile is judged by its own policy. It is mailed a warning for the warning
  limits it has already crossed and, at or below its own suspend threshold, it is suspended in the same pass, with no
  time to pay in between. The card saves an empty **Suspend at balance** field as 0, and an empty days field or warning
  row as 0, while the empty balance field shows `-100.00` as a placeholder. A balance threshold of 0 suspends a profile
  that owes nothing, and an overdue-days threshold of 0 suspends at the first overdue bill: an override switched on with
  empty fields, which did nothing until now, suspends at the first pass. A suspension disables the projects the profile
  pays for, deletes their running sandboxes (what is in a sandbox and in no snapshot is lost) and pauses their running
  servers. Before upgrading, open the **Automatic suspension override** card of each billing profile under Client area →
  Billing profiles, and for each override that is on, check that every threshold field holds the value meant, or clear
  it with **Clear override (use platform default)**. Neither the console, the Admin API nor the MCP tools list the
  profiles with an override, so each profile's card must be looked at. A site whose platform policy is on, and a profile
  without an override, see no change.

### Fixed

- **A billing profile's own suspension policy no longer does nothing while the platform policy is off** (#914, refs
  #891, `internal/platform/billing/suspension_job.go`, `internal/platform/billing/repo.go`, `docs/billing.md`,
  `web/admin/src/docs/content/platform-admin/billing/suspension.md`). The console's card says the override replaces the
  platform policy for that profile only, but the suspension pass and the review a payment runs both stopped when the
  platform policy was off. The pass now applies a profile's own policy whether the platform's is on or off; with the
  platform's off it loads only the `ACTIVE` profiles with an override, and a profile without one is not suspended
  automatically, as before. An automatic suspension is lifted by a payment that brings the account back within the
  policy; a suspension an operator made is lifted with **Resume**. Reseller profiles are not suspended automatically, as
  before. An override that is disabled, has no threshold or has a mode the pass does not know suspends nothing, as under
  a platform policy that is on. `TestProfileSuspensionOverride*` (`test/integration`) holds it. Not verified on a lab.
