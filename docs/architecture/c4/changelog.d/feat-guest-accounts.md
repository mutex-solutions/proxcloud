## 2026-12-31: Guest accounts bind invitations to one organization

**What changed:** `user.Repo` stores the guest identity from the sign-in guard alongside the provider alias when it creates a user. Organization and project invitations check the original address and the organization together. Project invitations use the project's current organization. No new table or index is needed.

**Why:** A guest's identity provider vouches for the address in one organization only. The guest's profile can change without changing that proof or confirming the address elsewhere.

**Diagrams updated:** none.
