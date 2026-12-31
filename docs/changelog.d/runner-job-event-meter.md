### Changed

- GitHub runner jobs are now billed on a site whose record has a measured S1(l) `pass` on every node. The billable time runs from the `runnerAssignTime` of the job's start event to the `finishTime` of its completion event. A job stays at zero when it started while a node was on trial for S1(l) or after the review had ended, when one of the two times is missing, when the result is not `succeeded` or `failed`, and when the site lost the job. The clock of the portal may differ from GitHub's by up to two minutes. A completion that comes late still corrects a zero once, on the invoice of the original month.

### Upgrade notes

- Jobs that started before the upgrade are not billed. A site that already has a price plan bills jobs only after you [add the rule for them](docs/github-runners.md#standby-and-job-prices).
- **Going back to an older version:** GitHub's events carry no repository ID, which older versions ask for in a job's record. They therefore show zero minutes for these jobs and add none of them to an invoice. What is already on an invoice stays. A job that starts or ends under the older version is not billed. After the next upgrade, the other jobs of the running month, and of the last month while its invoice is open, are added.
