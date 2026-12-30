### DBaaS — PostgreSQL query statistics

- Project service catalog offers query statistics only for PostgreSQL 18 on a compatible database chart. DBaaS persists explicit create intent as `postgresql.queryStatistics` in Argo CD Application values and carries it to physical restores before creating resources.
- The database chart maps this setting to the CloudNativePG-managed `pg_stat_statements.max` parameter. CloudNativePG owns preload and SQL reconciliation; project extension discovery is read-only for this name. DBaaS rejects post-create changes to the option and incompatible engine or chart changes.
