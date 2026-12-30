## 2026-12-30: Site-fenced function build attempts

**What changed:** The scheduler's executor adapter verifies the current platform binding, probe, egress policy, admission denial and capacity before creating one attempt pod. Source and registry credentials are separated by stage; observation accepts only the trusted push container's result for the attempt destination. The observer remains available after starts are disabled.

**Why:** Function builds execute a customer's Dockerfile. Consent to queue commits, or an existing template worker, does not prove this site can safely run them.

**Diagrams updated:** none. See `docs/github-app-registration.md` for the qualification boundary.
