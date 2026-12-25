### Added

- **The settings of managed services have a section Container registry**, with one switch. **No release has a registry yet**,
  so it is off and says so; nothing changes on a site that updates. When the platform's release has one, the switch opens and
  asks for the name, the address, the size, the quota of a project and the certificate
  ([details](docs/managed-services.md#container-registry)).
- **The price stands beside the switch.** Every price that is there is shown and kept. Without one 0.10 per GB-month is
  proposed on a site that bills in USD, and 0 is taken. `PUT /admin/platform/installations/{id}` takes it as `registryPrice`
  and stores the settings and the price together, or neither.
- **Nobody pays twice for stored images by accident.** While the settings have a registry on, a change under **Price plans**
  that adds a second rate for every customer is refused with `409`. Sites without a registry are not touched by this.
- **A Check row of the registry that fails says what to do.**
- **The window of a Remove says that every image goes** where a registry was built, names the functions that run them, and
  asks for the approval `delete the data`. It also says that this approval is for all data the platform holds, also on a site
  with managed S3 only.
