### Fixed

- Allowed CIDRs of databases and Kubernetes clusters: an empty entry (`{"allowedCidrs": [""]}`) is refused with `400`, at creation and with `SET_ALLOWED_CIDRS`. Before, it was dropped, and a list with nothing else in it opened the address to every source. Only an empty list does that now. A cluster's `allowedCidrs` that is not a list of strings is refused at creation too.
- GitHub runner sites: the check compares the installed Proxmox version of a node, not the one of an update that waits there. A refusal names both versions, the installed one and the one in the site record.
- Server page: a member without the right to manage cloud resources can no longer choose Eject ISO or the guest agent switch, and reads why. After a refused or unconfirmed change of the installation media, the page says that its state updates with the next check.
- Managed Vault page: the sign-in with a Kubernetes service account is off, with the reason, for a Vault administrator who cannot manage cloud resources. A missing item closes the panel again, except when a new application login names it.
- The configuration reference lists the `PROXCLOUD_GITHUB_RUNNER*` variables.
