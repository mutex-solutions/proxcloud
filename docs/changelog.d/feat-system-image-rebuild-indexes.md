### Added

- **Update system image** can rebuild ordinary PostgreSQL indexes with your approval. The dialog lists blockers separately
  and flags indexes with no rows to test. Searches may be slower until every instance runs the requested image and the
  indexes are back. After 30 minutes the page names the indexes still waiting for the update. If a build fails, you can
  copy its definition, try again or leave it out. A missing index does not hold a restore or an upgrade.
