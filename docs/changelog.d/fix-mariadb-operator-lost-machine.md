### Upgrade notes

- **MariaDB's operator runs twice where `dbaas` has more than one machine.** A platform that has the operator gets it with its
  next upgrade or apply: its pods are replaced one after the other, and no database restarts. The plan does not list it. With one machine
  nothing changes. No release sold MariaDB on a managed-services platform, so this can concern only one whose operator was
  installed through the API.
- **The provider's credential needs a new right for a new password of a MariaDB database**: `list`, `create` and `patch` on
  `connections.k8s.mariadb.com`. A managed-services platform gets it with `proxcloud-platform` 0.1.9, in its upgrade to this release.
  **On a database cluster you run yourself with MariaDB on it, which earlier releases support, apply
  `deploy/dbaas-cluster/rbac.yaml` again.** Until then the action answers `409` and changes nothing; before, it handed out a password
  that did not work for up to 11 hours.
- On a database cluster of your own, run the operator and its webhook on two machines
  ([how](docs/managed-dbaas.md#when-a-database-machine-is-lost-mariadb)).
- A site that does nothing keeps its databases and passwords, and only new passwords of MariaDB databases wait for the new right. This changes nothing for the other engines.

### Fixed

- **The loss of a database machine no longer takes MariaDB's operator along.** The operator and its webhook ran once, on the
  `dbaas` machines. When the machine of a primary held one of them, no other instance could take over until the machine was
  back. Now a second pod of each runs on another machine, and another instance took over in two of our tries, after 79 and 154
  seconds. It is not certain: in some cases writes still stop until the machine is back
  ([which](docs/managed-dbaas.md#when-a-database-machine-is-lost-mariadb)).
- **A new password of a MariaDB database works when it is shown**, for `app` and for a customer's own users. The operator
  looked at it only after 10 to 11 hours, and the old one worked until then. Databases that exist get this with their next reset.
  When the database does not take it in time, the old one
  is put back and checked, and the page says whether it works. Two resets at a time no longer mix, and the connection
  details show no password that was not checked ([details](docs/managed-dbaas.md#a-new-password-of-a-mariadb-database)).
