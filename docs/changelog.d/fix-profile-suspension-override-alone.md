### Upgrade notes

- **Check billing profile suspension overrides before upgrading** (#914, refs #891, `docs/billing.md`). With the
  platform policy off, an enabled profile override now applies. The first check (every 30 minutes) can send a warning
  and suspend in the same pass. Suspension disables the projects the profile pays for, deletes running sandboxes
  (unsaved work is lost) and pauses running servers. Review each profile under **Client area → Billing profiles →
  Suspend → Automatic suspension override**. There is no filter for overrides.
- **Old cards saved blank thresholds as zero.** Even an intentional zero cut-off is indistinguishable from a blank.
  Use a negative balance or a positive whole number of days. Fill in or remove each warning; zero warnings are valid.
  Invalid overrides are skipped without falling back to the platform policy. Disable the override's automatic
  suspension to exempt a profile, or clear the override to inherit the platform policy. Neither action resumes a
  suspended profile. No data migration runs. Before downgrading, correct or disable invalid overrides: an older
  release can suspend at zero with the platform policy on, and ignores overrides with the platform policy off.

### Fixed

- **A billing profile's own suspension policy applies even with the platform policy off** (#914, refs #891,
  `internal/platform/billing/suspension_job.go`, `internal/platform/billing/suspension_override.go`,
  `internal/platform/admin/billingprofile.go`, `web/admin/src/pages/clients/BillingProfileDetailPage.tsx`).
  The console and server reject incomplete enabled overrides. Only profiles in net debt can be suspended by an
  override. A payment can lift a suspension tied to a dunning process, including an operator suspension made during
  an open warning process. Otherwise use **Resume**. The platform policy for profiles without overrides is unchanged.
  Tested against disposable PostgreSQL and the mock console, not a live site.
