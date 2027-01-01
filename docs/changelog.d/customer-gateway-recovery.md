### Fixed

- The portal repairs a gateway server's firewall before restarting it, including after a restore or rollback, without changing the public card's address filter. After a database restore, the next sync reserves the gateway's private address again.
