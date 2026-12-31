## 2026-12-31: count running context uploads, change an S3 key one request at a time

**What changed:** The new table `sandbox_context_uploads` holds the size of each build context that is being uploaded. The API checks the project's 10 GiB and writes the row under one database lock per project; the upload itself runs without the lock and ends when its row does. An upload that finds the lock taken tries again for up to 30 seconds and holds no database session in between; the check itself may list and clean the bucket for at most 30 seconds. Create, rotate and delete of an S3 key hold one database lock per key, and a rotation on Ceph RGW leaves only the new key.

**Why:** The bucket lists an upload only when it is complete, so uploads side by side did not see each other. Two rotations that read the same stored key each made a new one, and only one of them was stored.

**Diagrams updated:** None. No new container or connection.
