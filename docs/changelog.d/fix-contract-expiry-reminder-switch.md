### Upgrade notes

- **Savings contract expiry reminders stop on a site whose switch is stored off** (#916, refs #891,
  `internal/platform/billing/reminder.go`). A site that entered reminder days under **System → Billing configuration →
  Settings** with **Savings contract expiry notifications** off has the switch stored `false`, and its customers were
  still mailed. From this release they are not: no reminder is scheduled and none already scheduled is sent. To keep the
  reminders, turn the switch on. A switch never saved (a configuration written through the Admin API without it) stays
  on, and the console now shows it on.

### Fixed

- **Billing configuration: the "Savings contract expiry notifications" switch stops the reminders** (#916, refs #891,
  `internal/platform/billing/reminder.go`, `internal/platform/billing/reminder_repo.go`,
  `web/admin/src/pages/system/BillingConfigurationPage.tsx`, `docs/billing.md`,
  `web/admin/src/docs/content/platform-admin/billing/savings-plans.md`). Neither the daily job that schedules the
  reminders nor the hourly job that sends or queues them read the switch. With it stored `false`, both now do nothing,
  in the default mode and with the mail outbox on, so a reminder scheduled while it was on is not sent either. Scheduled
  reminders are kept, and once the switch is on they go out: the customer gets one mail with the days left at that time
  and the contract's real end date, and nothing for a contract that expired or was renewed meanwhile. Reminders already
  queued in the outbox stay queued. Only a stored boolean `false` is off: a switch absent or stored as another value is
  on, and neither job fails for it. The console showed a switch never saved as off, so a save of any other field stored
  it off; it now shows it on. With the switch on the reminders are as before. Checked against PostgreSQL by
  `TestSavingsExpiryReminderSwitch*` (`test/integration/reminder_switch_test.go`), run in the integration step of the CI
  job `go-test`, and in the console's mock app by `e2e/billing-config-expiry-switch.spec.ts`, which no CI job runs. Not
  verified on a lab.
