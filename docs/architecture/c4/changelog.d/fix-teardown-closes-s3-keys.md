## 2026-12-31: a project's deletion begins with its S3 keys

`TeardownProject` replaces the project's own object storage key and deletes the extra ones before anything else
(`closeS3Keys`), on every pass. The platform keeps the new key, because the purge on Ceph needs it; `/s3-credentials` no longer
answers it. Before, the keys worked until the store user was purged, which COMPLIANCE retention can hold up for months.
