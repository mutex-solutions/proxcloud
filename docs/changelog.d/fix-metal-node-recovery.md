### Fixed

- New Proxmox server enrolment rejects reserved installer names before installation. The installer reports inventory conflicts in its journal and gives recovery steps for SSH host key and package failures without printing package credentials.
- `make remove-node` removes the former member from `servers.yml` without changing manually maintained inventory. An interrupted node test now explains when an untagged test VM needs verified manual cleanup before a retry.
