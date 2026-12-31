### Fixed

- **A custom role that could remove an organization admin before the Vault permissions came can do it again.** `ADMIN` gained `vault:read`, `vault:write` and `vault:admin`, so a manager with a custom role got `403` when removing an admin, changing an admin's role or withdrawing a pending admin invitation. Granting `ADMIN` still needs all of its permissions.
