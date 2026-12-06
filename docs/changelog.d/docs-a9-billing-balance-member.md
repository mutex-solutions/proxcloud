### Changed

- **Billing: the docs and the cost tool say what a negative balance does, and what a `MEMBER` reads** (#685, refs #660,
  `docs/billing.md`, `docs/auth.md`, `web/client/src/docs/content/concepts/billing-and-metering.md`,
  `internal/platform/mcp/tools_client.go`; texts only, no API change). No create reads the balance: a create is refused
  through a suspension of the billing profile, and automatic suspension is the operator's policy, off until the
  operator turns it on. `docs/billing.md` (section 10) says so, with the `BALANCE` policy that stops a profile at
  zero and the 30 minutes a pass can take, and names the three requests that do read the balance and are refused
  below zero (the owner's delete of the profile, and a project's change of billing profile or of organization); the
  customer docs page on billing gains "What a negative balance means"; both say what a suspension does to what runs
  (servers are paused and come back on the resume, running sandboxes are deleted and do not), and so do the
  operator's texts that said a suspension keeps the data (the suspension page and the billing-profile reference of
  the operator docs, the MCP tool `suspend_billing_profile`); the "Balance" bullets of the customer docs say what the
  balance counts; `docs/billing.md` adds that a limit of 0 also suspends a profile at exactly 0 and that the resume
  of a paused sandbox is not offered today, suspension or not;
  the MCP tool `get_project_cost` says it in one sentence. `docs/auth.md` now lists what the built-in `MEMBER` role
  reads of billing (the organization's profile, balance, bills and payment history, also for projects they are not a
  member of, and no change of any), that under a custom role without the `billing_profile:*` patterns the organization's
  billing routes that read a profile's bills, transactions, cards, credits or savings refuse (`403`) and the profile
  list answers empty, and the four reads
  such a role does not withhold: the read of one profile (`GET /billing-profile/{billingProfileId}`), which answers
  the summary with its balance to every member of the organization; the project's billing summary
  (`GET /project/{id}/billing`), which every member of the project can read; the `unpaidBills` count of the project's
  resource statistics (`GET /project/{id}/resource/count`), which asks only for `project:cloud_resource:read`; and
  `cost-info` and search for a project `OWNER`. The same file now calls `/openapi.json` what it is: a stub with no
  paths, and the liveness target.
