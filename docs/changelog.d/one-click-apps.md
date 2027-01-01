### Added

- Enabled one-click app installation on Proxmox. Apps are off by default; operators select which apps to offer in **System → Apps**. The portal creates and configures the servers, opens the app's ports after health checks pass, and lists any outstanding DNS tasks. There is no separate app fee: servers, disks and public addresses are billed at their usual rates, including resources retained after a failed install. This release does not include uploaded apps, automatic app updates or periodic app health checks.
- Customers can retry a failed install, repair an app, change its settings or update it to a newer version shipped with the release. Turning off an offer does not disable these actions on installed apps.
