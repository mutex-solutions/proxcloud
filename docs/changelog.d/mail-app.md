### Added

- **Mail server** is a preview app, off by default. It installs Mailu for mailboxes and webmail and Proxmox Mail Gateway for filtering. Each server needs 2 vCPU, 4 GiB RAM and its own public IPv4 address. The operator decides whether the gateway may send directly on TCP port 25. Customers can use a relay instead. Ordinary servers can still send as before. There is no daily backup or update rollback.
