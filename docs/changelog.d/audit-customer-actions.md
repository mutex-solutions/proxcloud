### Fixed

- The audit log of a project now also shows these actions of its members, which left no entry before:
  - deleting or changing an object in a bucket, creating a folder, changing bucket metadata, and creating a download link;
  - listing the extra S3 access keys together with their secrets. The settings of a bucket now ask for the key names alone;
  - through the E2B API: reading or connecting to a sandbox (both return its access token), changing its timeout or its
    network rules, deleting a paused sandbox, taking a snapshot, and building, importing, tagging, renaming or deleting a
    template;
  - importing, uploading, completing and deleting an ISO.

  Each request that succeeds is one entry. No entry holds a secret, a token or the source URL of an ISO.
