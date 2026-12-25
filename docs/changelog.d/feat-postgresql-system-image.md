### Upgrade notes

- **For Update system image the API must reach the databases**: port 5432 of the load balancer range of the database cluster.
  A database with Allowed CIDRs must admit the address the API comes from, so tell your customers which one that is.
  Without the route nothing breaks: the update is refused and says so
  ([Routes](docs/managed-services.md), [the update](docs/managed-postgresql-version-baseline.md#update-in-place-the-owner)).
- **PostgreSQL on Debian 13 does not know 113 old names of time zones** (`Asia/Saigon`, `Asia/Calcutta`, `US/Eastern`,
  `Europe/Kiev`), **and its pgcrypto has no `bf`, `des`, `cast5`, `md4` and `whirlpool`**. This holds for every database made
  since chart 0.6.0 and for one that takes the update: an application that signs in with such a zone is refused, or can get
  another time, and values encrypted with such a cipher cannot be read. Tell your customers before they update or copy
  ([what to change](docs/managed-postgresql-version-baseline.md#time-zones-ciphers-and-rounding)).
- **On a database cluster you run yourself, `bump-chart` a PostgreSQL database with several instances and a chart before 0.6.0**
  before its owner updates the image, once the provider names `database-cluster` 0.6.3 or later. CloudNativePG refuses the parameters of those
  charts together with a new image, so the update answers `409` until then. The upgrade of a managed-services platform sets them.

### Added

- **A PostgreSQL database made on Debian 11 can be updated to the image on Debian 13 in place**, with the button **Update
  system image** beside the notice on its page, or the action `UPDATE_SYSTEM_IMAGE` (`internal/cloud/dbaas/systemimage.go`,
  `docs/api.md`). The major version of PostgreSQL, the data and the address stay the same. Before, the only way for a customer was
  a copy into a new database. ProxCloud first looks into every logical database and changes nothing unless every index,
  constraint, partition key, generated column and row filter of a publication uses only what is proven not to depend on the
  operating system. It names the others and says what to do. A collation of ICU or glibc, a time zone other than `UTC`, `atan2`
  and every function of the customer's own are refused there; [the list](docs/managed-postgresql-version-baseline.md#what-passes-and-what-is-refused).
  A database that is not ready, is restored, scaled or upgraded, or whose disk is full is refused as well. The page shows when
  the update is over.
- **A restore to a time before that update opens on the old image**, as the database was then. The restored database has the
  notice and the button again.
