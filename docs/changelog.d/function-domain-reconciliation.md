### Added

- Public function domains now verify their traffic CNAME, get and renew a scoped TLS certificate, and publish short-lived routing data to the public edge. Retiring a domain releases its certificate and hostname after the expiry window, even if its edge is unreachable.
