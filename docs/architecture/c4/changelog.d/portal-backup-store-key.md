## 2026-12-31: the portal database has its own key on the installer's store

- The installer's bucket `cnpg-backups` gets the user `cnpg-backups-portal`, which reads and writes only below the folder `portal/` (a listing without a prefix also shows other file names), and a lifecycle rule for that folder that removes noncurrent versions and expired delete markers once their Object Lock ended.
