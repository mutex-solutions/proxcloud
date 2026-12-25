### Upgrade notes

- **Nothing changes for a site that does nothing.** This is about MySQL, Valkey, Kafka, OpenSearch and FerretDB, which are
  there only where an operator listed them in the settings of a databases provider. A platform that ProxCloud installs does
  not offer them. No database, chart, offer or bill changes. Customers who have such a database read other texts.
- **If you offer one of them, look at your offer.** MySQL: stop selling it, nobody can log in to a database and its backups
  fail. Kafka and OpenSearch: three instances only. Valkey and FerretDB: one instance only, and Valkey only as a cache.
  `"closed": true` stops new, empty databases of an engine and leaves the ones that exist alone. Keep the versions that your
  databases have ([what was tried of each](docs/managed-dbaas.md#what-was-tried-of-the-other-engines)).
- **The operator versions in the documentation are those that a new cluster was tried with.** Moving a running operator to them
  was not tried. Strimzi 1.4.0 does not run Kafka 4.2.x: move such databases to 4.3.0 first.
- **Do not save the form of a platform's databases provider where the platform has object storage.** A save loses the settings
  of its backup store, and the portal then refuses every action on that provider's databases until the next apply of the
  platform. The form now says so, and the operator's guide says how to change the engines through the API
  ([details](docs/managed-dbaas.md#provider-registration)). This is not new in this release.

### Fixed

- **The guides and the consoles say what was tried of these engines, instead of what several instances do for PostgreSQL.**
  Each was tried with its real operator on a local cluster: Strimzi 1.4.0, OpenSearch operator 3.0.0, valkey-operator 0.9.0,
  CloudNativePG 1.30.2 and Percona Operator for MySQL 1.3.1. The customer's guide has a short table of them.
- **The form for a new database, the page of a database and its dialogs no longer promise what these engines do not do**
  (`web/client/src/pages/platform/DatabasesPage.tsx`). They call several instances of MySQL, Valkey and FerretDB, and brokers
  added to a Kafka database, no longer "high availability". With one OpenSearch node they say that a new size, setting or
  version never takes effect. For MySQL they say not to use it, and that a restored database can be ready and empty. A delete
  of an OpenSearch or MySQL database says that its disks stay until the project's last database is deleted.
- **The two size settings of Kafka ask for a plain number of bytes**, in the help, the limits and the refusals
  (`internal/cloud/dbaas/parameters.go`): with `1MB` the database does not become ready. The two eviction settings of Valkey
  say that they have no effect: the database has no memory limit. What the API accepts is the same.
- **The form of a databases provider says which engines not to offer**, and its example no longer shows MySQL.
