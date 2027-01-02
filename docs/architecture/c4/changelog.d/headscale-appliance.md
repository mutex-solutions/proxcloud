## 2026-12-31: Headscale appliance network boundary

One public VM runs five digest-pinned containers. Caddy terminates TLS, and the router resolves the public hostname to Caddy on the private bridge. The router has its own kernel TUN namespace. Its default-deny forwarding rules apply the selected IPv4 ranges in both directions before Docker translates traffic to the VM's private address. A settings run stops that namespace before changing routes, without removing the router identity or SQLite state.
