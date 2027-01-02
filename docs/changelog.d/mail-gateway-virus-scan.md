### Fixed

- **Mail server: viruses were delivered.** On a real Debian 13 server AppArmor kept the virus scanner of the mail gateway from
  reading incoming mail, and the gateway then accepted every mail without a check. The scanner may now read it. A mail that
  cannot be scanned, for any reason, is no longer accepted: the sender gets a temporary error and tries again. The health
  check of the gateway scans a harmless file and the standard test signature the way a mail is scanned.
- Mail server: an install on a network without outbound DNS now stops with a message that names the closed port, for both
  servers.

### Upgrade notes

- Installed mail apps get the repair only with **Update to** 1.0.1 on the app page. **Repair** keeps the installed version. Tell
  your customers with a mail app to update now.
