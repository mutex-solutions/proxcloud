### Fixed

- A project whose buckets hold objects under Object Lock can be deleted. Before, its deletion hung on RustFS until the retention of every object had ended. Its locked versions, delete markers, open multipart uploads and objects under a legal hold now go with it, also where a bucket policy denies everybody. A customer's delete of one bucket is still refused while objects are in it. Only `COMPLIANCE` retention, which a customer can set with an S3 client, still holds a deletion until it ends.
- While an object store refuses to delete a project's buckets, the operator sees the reason on the project's page and in the Admin API (`provision_failures`), not only in the log.
