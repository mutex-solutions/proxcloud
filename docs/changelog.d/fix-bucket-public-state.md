### Fixed

- **A bucket that the internet could read was shown as private.** The console and `IS_BUCKET_PUBLIC` looked only for the portal's
  own policy statement. A bucket that a customer opened with a policy of their own (`Principal: "*"`) was shown as private, and
  `MAKE_BUCKET_PRIVATE` reported success and left it open. Now the whole policy counts, on Ceph also the bucket ACL, for reading,
  listing and writing apart. A policy that cannot be judged for sure is shown as "Custom policy, may be public".
  **Operators and customers: open each bucket that has a policy of its own once, and check who can use it.**
- Making a bucket private removes every statement that gives something to a caller without a key, also the customer's own, and
  keeps grants to keys and every `Deny`. The console lists what goes and asks first. The portal reads the policy back; when the
  bucket may still be public the answer is `409` with the names of the statements.
- When the store does not say who can use a bucket, the API answers `503` and the console shows "Access unknown". Before, both said private.
- The audit log records `MAKE_BUCKET_PUBLIC` and `MAKE_BUCKET_PRIVATE`.
