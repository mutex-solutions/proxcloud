### Fixed

- Where another organization pays for a project, `GET /project/{id}/billing` and the `unpaidBills` count showed that
  organization's contact details, balance and unpaid bills to every member of the project. Who may not read the billing
  profile there now gets its id, status and currency only, and the console says so on its billing pages.
- Deleting a project with object storage no longer stops for ever at an object whose name holds a character that XML has none
  for.
- The S3 keys of a project stop working when its deletion begins. They stayed valid until the last object was gone, which
  can take months with COMPLIANCE retention. In the grace time of a scheduled deletion they still work.
- A custom organization role can no longer be given `organization:delete`. It never had an effect: only an owner deletes an
  organization, and everybody else now gets a `403` for it, not a `400`.
- Saving a provider refuses a default project quota with a limit that is not a whole number, as the quota page does.
- The services cluster's kube-vip image is named by digest, and from cluster chart 0.3.6 so are the storage images beside
  a tenant cluster's control plane.

### Upgrade notes

- Running `make services` (stage 50) again on a site with its own services cluster replaces that cluster's control plane machine
  once, because its kube-vip image is now named by digest. It needs one spare address and room for one more control plane VM
  while it lasts, see [the installation guide](docs/install.md). An upgrade of the portal alone does not do this.
