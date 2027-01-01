### Fixed

- Sign-in provider warnings that ask for the realm job now say to run it with `IMPORT_CACHE_ENABLED=false`: a plain second run skips an unchanged realm file and repairs nothing. The Single Sign-On guide has the commands.
- A Vault request refused because maintenance is off, the continuity storage is not open, or a protected record or project record cannot be used now leaves a warning in the API log.
