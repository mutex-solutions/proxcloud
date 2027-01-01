### Fixed

- Adding or removing a bucket lifecycle rule now preserves unchanged rules, including Ceph archive-zone filters and RustFS version cleanup. The portal refuses to resend an unrecognized filter. Previously, a filtered expiration could apply to the whole bucket, and a rule that only removed expired delete markers could prevent a save. If you edited rules in the portal, check their scope with an S3 client.
- Upgrading a management HA installation from v0.20.0-rc.1 now raises Traefik's upload timeout from 60 to 3660 seconds when the installer's original values are unchanged. Site-specific overrides stay in place.
- Provider connection saves now accept `prometheusAuth` when changing the Prometheus address. Provider creation stores these credentials encrypted and no longer returns the request block.
