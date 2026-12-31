## 2026-12-31: Invoices wait for authorized S3 periods, and approved periods are posted by a job

**What changed:** The bill sender's backlog check also reads the S3 tariff authorizations: the original invoice of an authorized payer and month stays open until the period has a posting receipt or a recorded no-charge reason. Both decisions and the operator's approval are columns of the authorization row. An opt-in scheduler job (`s3PeriodPosting`) posts approved periods through the same transaction and receipt as the manual command.

**Why:** Evidence for a month arrives after the invoice of that month used to be issued. An issued invoice is never reopened and a charge is never carried forward, so the invoice has to wait, for the payers who opted in only.

**Diagrams updated:** None. No new container, network path or data store.
