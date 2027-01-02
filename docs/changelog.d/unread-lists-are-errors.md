### Fixed

- A bucket that could not be read was shown as empty. `LIST_OBJECTS` now answers the error, with the advice to rotate the
  project's S3 key when the store refuses it, and the bucket's page shows it with a **Retry** button.
- The same for other lists of the client console: volumes, snapshots, buckets, file shares, servers and their tabs, DNS
  zones, key pairs, security groups, the images and flavors of a new server, the networks and sizes of a new app or
  cluster, apps, coding keys, role permissions, saved cards, payment methods, payments, bank transfers and spend. A page
  that is put together from several sources names the one that failed and still shows the rest.
- Bucket settings name the parts the store did not answer for (`unread`) and do not offer to change them from a blank.
- Usage and quota, search, server events, paused sandboxes, sandbox templates and the project's locations answer an error, not
  zero or "none", when they could not be read. The removal of a project no longer counts paused sandboxes it could not read as
  removed.
- Operators: the dashboard figures, regions, images, flavors, unpriced flavors, GPU capacity, template updates, collect
  transactions and validation requests show an error with a retry, not an empty list or "every flavor has a price". The address,
  tax, quota and suspension forms of a billing profile are not shown when their values could not be read, so a save cannot blank
  them. The list of billing profiles leaves out a balance or a monthly cost it could not read, and the page says so instead of
  showing 0. The platform check says so when it could not read where Vault stands.
