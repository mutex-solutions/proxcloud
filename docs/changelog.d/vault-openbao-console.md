### Added

- An operator can serve the browser console of OpenBao for the Vault of a platform. It is off by default and is turned on with `"ui": true` in the enrollment of the workload edge, followed by a restart of the voters. People with Vault read access then see **Open in OpenBao** under **Connect**. The link opens the console in the namespace of the project, where they sign in with their own account. The console gets no other access than the `bao` command line has.
