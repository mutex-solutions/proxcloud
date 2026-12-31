### Fixed

- Managed databases: a new password for a PostgreSQL user works at once. Before, the old password could go on working for a while and the new one was refused.
- Managed databases: on a provider with registered creation (`config.database.lifecycle`), a setting from the create can be removed again. Before, turning the backup schedule or the query statistics off answered success and changed nothing. Make such a change again if it had no effect.
- Managed databases: a PostgreSQL user name that starts with `pg_` or `cnpg_` is refused. CloudNativePG does not take such a user, and no later change reached a database that had one. Remove the user to repair it.
- Managed databases: a backup taken by hand stays in the list when the next one is taken (PostgreSQL, FerretDB and MySQL, with database chart 0.8.1), and a new one is refused while the last one is not completed.
- Managed databases: a restore from a PostgreSQL database whose system image is being changed, or whose indexes are being rebuilt, says so and that it is possible afterwards. Before, it asked to refresh the source, which did not help.
