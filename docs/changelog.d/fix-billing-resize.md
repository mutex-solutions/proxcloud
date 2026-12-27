### Fixed

- **Billing and the month-end forecast now count hours and minutes after a resize.** A lower rate could stop charges for servers, server protection and snapshots, volumes, project images, shares, Kubernetes control planes and database clusters. The open bill for the running month keeps the old counting. The fix starts with the next bill.
