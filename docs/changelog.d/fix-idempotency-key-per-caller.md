### Upgrade notes

- **`Idempotency-Key` records of `0.13.0` are not found after the upgrade.** A key is now remembered per project and
  caller, and the record's id changed with it. A retry after the upgrade of a create that began before it is a new
  create, not a replay or a `409`. Only the customer console's server create sends a key, one per submission: upgrade
  when no server is being created, as for `0.13.0`. A portal rolled back to `0.13.0` does not find the new records
  either; all of them run out within 24 hours.

### Security

- **An `Idempotency-Key` is the caller's, and the body is kept as an HMAC** (#639, refs #585). The key was remembered per
  project: two members of a project who sent the same key and body shared one record, and for a keypair (a user's
  resource, with no project) the second member was answered with the first member's keypair row and got no keypair of
  their own. The key is now remembered per project and caller (the token's issuer and subject). The body was kept as a
  plain SHA-256, and a server create's body carries its `adminPass`: whoever could read the `cloudIdempotency` table
  could test guesses of that password for 24 hours, where the seed keeps only a bcrypt hash. It is now an HMAC-SHA256
  under a key derived from the encryption key (`proxcloud.encryption.default.key`). The integration test covers both,
  and a replay whose record names another project's row, a check that no test covered
  ([api.md](docs/api.md#creating-a-resource-once-idempotency-key)).
