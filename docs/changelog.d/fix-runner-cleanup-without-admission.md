### Fixed

- Runner VMs are stopped at their host deadline, and drains and removals finish, when the API restarts with a missing, refused or expired runner site record. No new runner VM or registration is possible in that state, and the runner preview says so.
- Runner VMs that are being removed are now deregistered at GitHub when their project is disabled or being deleted, or their site record has expired, so they no longer block the deletion of the project.
