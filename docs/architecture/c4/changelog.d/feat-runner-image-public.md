## 2026-12-31: The GitHub runner image is a public package

**What changed:** The runner image takes the same build, export, publish and attestation workflows as the other VM images. Its cold boot goes through the guest agent, because SSH is masked in it. Template updates reads the operator's approved digest directly from the public package, beside the VM catalog. The offline private packaging tool, its builder enrolment and the digest embedded in the API are gone; the operator's approvals file is the only image approval.

**Why:** The private route needed a builder that does not exist, so no usable image could come out of it. The image holds public software only. Keeping it out of the catalog, not keeping it secret, is what keeps it away from customers.

**Diagrams updated:** none. See `docs/runner-image.md`.
