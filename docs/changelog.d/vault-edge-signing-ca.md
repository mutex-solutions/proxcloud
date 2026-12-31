### Fixed

- Managed Vault: the enrollment of the workload edge refused a signing CA made with a plain `openssl req -x509`, because such a certificate states no key usage. The operator guide now has the commands for the edge and listener certificates.
