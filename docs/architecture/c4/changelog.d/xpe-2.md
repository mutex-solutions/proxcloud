## 2026-12-31: Reconcile network peering rules

The API maintenance scheduler applies and repairs peering rules under the SDN lock. Withdrawal marks ended flows before removing the ACCEPTs and is recorded only after every location confirms removal. Project teardown verifies withdrawal locally before deleting networks. For a same-location peering, teardown records withdrawal before the range can be reused; for a cross-location peering, the sweep still checks the remote site.
