## 2026-12-31: The end of a project empties locked buckets in steps

**What changed:** Where a store refuses the forced delete of a bucket, the object store client (`objectstore_purge.go`) deletes the bucket's policy, its versions with the governance bypass in batches of 500, its open multipart uploads and then the bucket. RustFS does this with the store's root key and takes the lock of the store's policies for each step alone, with a new check of the ownership; Ceph does it with the project's own key. The teardown records a refusal in the project's `provisionFailures`.

**Why:** RustFS refuses the forced delete of every bucket with Object Lock, so such a project stayed `DELETE_IN_PROGRESS` until the last retention ended. One lock for the whole purge would stop every bucket create on the store for as long as it runs.
