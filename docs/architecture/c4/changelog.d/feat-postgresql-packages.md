## 2026-12-31: PostgreSQL packages and their history

**What changed:** The database chart renders PostGIS core and pg_cron as CloudNativePG image volumes. DBaaS records on the ArgoCD Application since when a database has had which startup options and package digests. The record starts at the creation and grows only from syncs of ArgoCD that succeeded; a time that neither covers is marked unknown. A restore resolves the options for its target time from it before it writes anything, and refuses an unknown time.

**Why:** A physical backup brings the SQL objects of an extension, not its library or the preload. The values of the source have only today's options, and ArgoCD keeps ten syncs. Restored pg_cron jobs start paused, so that they do not run in two databases.

**Diagrams updated:** None. The portal, ArgoCD, chart and CloudNativePG boundaries are unchanged.
