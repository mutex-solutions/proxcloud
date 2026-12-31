## 2026-12-31: Startup options of a running PostgreSQL database

**What changed:** DBaaS changes the query statistics, pgAudit and package values of an existing Application in one guarded patch, under the lock that restarts and image updates share. Before the write it reads the instance pods, the CloudNativePG backups and, when an option goes or `pg_cron` gets a logical database, every logical database. Project sync derives the state of each option from the Cluster and its pods. The list of extensions also asks the writer what it has loaded, and no package extension is created before both agree.

**Why:** Application values say what is asked for, not what runs. A package that is taken out while a database uses it breaks its queries, and an extension that something depends on stops CloudNativePG's reconciliation. All other changes of a database still cannot touch these options.

**Diagrams updated:** None. The portal, ArgoCD, chart and CloudNativePG boundaries are unchanged.
