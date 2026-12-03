## 2026-12-03: an Idempotency-Key is the caller's, and the body is kept as an HMAC (#639, refs #585, no new element)

**What changed:** no container, component or relation. `project.Handler.idempotentCreate`
(`internal/platform/project/cloud_idempotency.go`) remembers a key per project and caller: the record's id is the hash
of the project, the token's issuer and subject and the key, and a request without a caller in its context ignores
the header. The request hash is an HMAC-SHA256 of the body under a key derived from the encryption key
(`proxcloud.encryption.default.key`, label `proxcloud/cloud-idempotency/v1/request`); `SetIdempotency` takes that key
and `cmd/api/main.go` passes it.

**Why:** two members of a project who sent the same key and body shared one record. For a keypair, a user's resource
with no project, the replay's project check let the row through, and the second member was answered with the first
member's keypair row and got no keypair of their own. The plain SHA-256 of a server create's body, which carries its
`adminPass`, let whoever reads the `cloudIdempotency` table test guesses of that password for 24 hours; the seed keeps
only a bcrypt hash. The label keeps the HMAC from ever equalling a key the strict-blob scheme derives from the same
secret. The integration test now covers both, and the replay's project check, whose removal left it green.

**Diagrams updated:** `c3-components.md`, the Request limits row.
