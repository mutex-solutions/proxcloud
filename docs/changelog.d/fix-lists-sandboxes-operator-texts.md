### Fixed

- **Servers and Networks show every row again.** When the newest 50 entries were all load balancer machines or hidden networks, the page said there were none. It now offers **Load more**.
- **Paging backward skips nothing.** `before=<prevMarker>` left out the row nearest to the marker in invoices, transactions, resources and audit logs.
- **A keepalive never shortens a sandbox.** Two `refreshes` or `connect` calls at once could leave the shorter time, on the sandbox or only on its bill. `timeout` can still shorten.
- **Deleting a sandbox template removes all its build contexts**, also when there are more than 1,000. When the build storage fails, or an upload is still running, the delete answers 503 and can be repeated; before, the files stayed and counted against the project.
- **Imported templates and jobs stay usable while GitHub is away.** Template updates hid them, and with them **Withdraw**, when the saved token could not be checked.
- **Template updates no longer offers an update that a sandbox provider cannot take.** A provider without a template registry or mirror account shows the reason on the button.
- **Operators who manage operator roles can choose a role** without also holding `admin:role:read`. The list in the dialog was empty before.
- **Suspension warnings count as sent only when the mail went out.** Without a mail server, or when it fails, the next pass tries again. Warnings to a mail server that hangs leave every pass the time to suspend. The billing callback `POST /internal/v1/notify` answers `sent: false` in the same cases.
- **Cleaning up ISO images reaches every one of them**, also with more than 64 open operations.
- **Backups of deleted databases expire also in a bucket with many old rules.** The check of the old rules could use up the time and block the deletion of the project.
- **The audit log names the role a project member had at the moment of the change**, also when somebody else changed it just before.
- **Clearer texts** where a project has no provider for object storage, file shares or DNS zones, and where a location has no backup store for a change of PostgreSQL options: both now say to ask the platform operator.

### Upgrade notes

- **Old marks stay.** A suspension warning that an earlier version marked as sent without a mail server is not sent again.
