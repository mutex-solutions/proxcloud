### PostgreSQL query statistics

- Opt in to `pg_stat_statements` when creating a PostgreSQL 18 database on a location with database chart `0.7.5` or later. CloudNativePG manages the extension across the cluster. Existing databases are unchanged, and physical restores inherit the source's choice.
