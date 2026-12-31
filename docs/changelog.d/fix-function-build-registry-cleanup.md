### Fixed

- Function builds now release their temporary registry tags after deployment pinning or abandonment. The registry job retries failed cleanup and reclaims obsolete build images without removing images needed by waiting builds or retained deployments.
