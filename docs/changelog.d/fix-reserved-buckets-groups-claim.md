### Fixed

- A bucket on a RustFS store can no longer get a name that the site's S3 gateway keeps for itself, such as `assets`, `static`, `api` or `admin`. The create worked, and then every S3 call to the bucket answered 403. It is now refused with a clear message. A bucket that already has such a name cannot be used through the S3 endpoint: delete it and create one with another name.
- Company SSO with a groups claim that is a URL, such as `https://example.com/groups`, now maps groups to roles. Keycloak read the dots in the name as a path and never found the claim, so people got the default role. Save the SSO settings once more to repair a provider that is already set up.
