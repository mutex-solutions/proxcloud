## 2026-12-31: Verify bucket object-lock state on project detail reads

**What changed:** The project handler verifies the project/service binding and refreshes the bucket via `GetBucketDetails`, recording whether the live S3 `GetObjectLockConfiguration` call produced a definitive boolean before cached fallback runs. Only the detail GET response copy carries `data.objectLockReadback` (`live` or `unavailable`). Lists, actions and the database cache never store the marker.

**Why:** Bucket detail refresh is best effort and preserves the last known `objectLockEnabled` when the object store or S3 lock query fails. Returning a cached boolean without a freshness marker could mislead a read-only IaC client during import or replacement planning.
