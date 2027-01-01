### Fixed

- Proxmox could report a successful cluster SDN apply even when a node failed to reload its network, leaving tenant DNS or Internet access broken with no provider warning. ProxCloud now checks node reload tasks, logs each observed failure once, and shows the affected node and repair instructions on the provider page and in **Test connection**. The warning clears after a later successful SDN reload on that node or when the node is no longer listed as a cluster member. Network requests do not wait for this check.
