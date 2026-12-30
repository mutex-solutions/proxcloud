### Added

- Set **Guest DNS servers** on a Proxmox provider to give new servers and load balancer appliances reachable resolvers without changing node DNS. The setting applies on networks without DHCP when the VM template does not specify DNS. Existing guests are unchanged. See #1259.
