### Fixed
- A container registry mirror that was refused for a full quota goes on with its life cycle rules, so old cached tags are removed and free space.
- When mirrors are switched off, projects that still have a mirror keep the Mirrors tab and can remove it with its cache.
- A platform apply with registry mirrors off removes the mirror worker's Deployment, Service and network policy.
