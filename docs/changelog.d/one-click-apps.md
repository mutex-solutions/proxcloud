### Added

- One-click apps on Proxmox. Operators choose which apps to offer in **System → Apps**, which also shows the images each
  app needs and where they are missing. Every app is off by default, and turning an offer off stops new installs only
  ([operator setup](../cloud-integration.md#one-click-apps)).
- Customers install an app from one form that shows the price and the DNS changes before they order. The portal creates
  the servers, opens the app's ports after the health checks pass, gets and renews the certificate, and lists the DNS
  records that are left to do, as the last DNS check found them. Generated logins and the install log need a separate,
  audited request.
- Customers can retry a failed install, repair an app, change its settings, update it to the version shipped with the
  release, and delete it with its servers, disks, addresses, certificates and the DNS records the portal wrote. An
  address is given back only when no DNS record of the app can point at it any more. Deleting a project removes its apps.
- An app's server can be started, stopped, opened in the console, backed up and given security groups. Changes that would
  break the app are refused. Its outbound traffic reaches DNS and public addresses, but not private or management
  networks or TCP port 25 ([security model](../security-model.md#what-separates-projects)).
- There is no separate app fee: servers, disks and public addresses are billed at their usual rates, also when an install
  failed and they are kept. Uploaded apps, automatic updates and periodic health checks are not part of this release.
- The row of a server whose create failed says why as a code (`data.createFailure`) and, when a VM may be left, which one
  to look for (`data.createBuild`).

### Fixed

- Giving back a server's addresses no longer takes the addresses of a new server that got the same VM number meanwhile.
- Deleting an old public address no longer unplugs the public network card of a new server that got the same VM number.
- Detaching a server's public network no longer gives back an address of another project or an earlier server that is still
  recorded under the same VM number.
- A server create that is run again removes its own unfinished VM only, also when another VM has its name and number.
