### Fixed

- Changing a database backup schedule no longer replaces unlimited retention with 30 days. The console checks the
  database and location before submitting, and keeps drafts and backup history separate when switching databases
  (#946, `web/client/src/pages/platform/DatabaseBackups.tsx`, `web/client/src/pages/platform/backupPolicy.ts`).
