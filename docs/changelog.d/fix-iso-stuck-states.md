### Fixed

- An ISO no longer stays reserved for ever after an attach that failed. When Proxmox refuses the attach, the ISO is free at once. When the result is unknown, **Eject ISO** on the stopped server frees it, also if no ISO shows as attached.
- Operators can finish the removal of an ISO whose original storage is lost. **Storage → Unconfirmed ISO copies** on a Proxmox provider ends the charge and removes the entry, with an audit record. It deletes no file.
- The same card settles a copy whose reply was lost. Until now this needed a call to the API.
- An ISO import by URL continues when the browser tab closes or a gateway times out before the download ends.
