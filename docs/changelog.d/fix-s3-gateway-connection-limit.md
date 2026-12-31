### Fixed

- **One address can no longer take all connections of the S3 gateway.** The gateway limited the requests of each source address, but not its open connections, so a single client could leave no room for the others. One address now holds at most 256 of the 1,024 connections of a gateway pod; clients behind one NAT address share them. The admin ports of the stores now close a connection from an address outside `adminSources` before the TLS handshake instead of answering 403. This needs services gateway chart 0.5.5.
