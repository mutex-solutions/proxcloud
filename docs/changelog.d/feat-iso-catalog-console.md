### Added

- Provider managers can import a reviewed official ISO, follow its download and check, and acknowledge its licence on the **Storage** tab of a Proxmox provider in the admin console.
- Provider managers can remove a catalog ISO that ProxCloud imported once no server uses it. The API deletes only the exact file it recorded at import. Older catalog entries without an import record cannot be removed this way.
