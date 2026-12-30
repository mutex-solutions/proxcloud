### Changed

- Added explicit `vault:read`, `vault:write` and `vault:admin` permissions for Managed Vault. Organization owners and admins and project owners have all three. Members, existing project tokens and the custom role wildcard `*` do not gain them. Managed Vault remains off.
