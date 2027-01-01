### Added

- An app can be deleted through the project API, with its servers, disks, addresses, certificates and the DNS records the
  portal wrote for it. Addresses are given back only when no DNS record can point at them any more, and a VM that took the
  number of an app's server is left alone. Deleting a project removes its apps in the same way, and a suspension waits
  for the step of an app that is at work before it pauses the servers. No apps are offered by default.
- The row of a server whose create failed says why as a code (`data.createFailure`) and, when a VM may be left, which one to
  look for (`data.createBuild`).

### Fixed

- Giving back a server's addresses no longer takes the addresses of a new server that got the same VM number meanwhile.
- A server create that is run again removes its own unfinished VM only, also when another VM has its name and number.
