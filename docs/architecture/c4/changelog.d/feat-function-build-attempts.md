## 2026-12-30: Function build attempts and rollout claims

**What changed:** The scheduler commits a bounded attempt and dedicated usage row before dispatch. It observes the named pod, revokes its writer on completion and archives usage. Cleanup waits for log capture or explicit loss. The rollout claim locks the source and build and binds the digest, build and deployment IDs; only the named deployment settles the build.

**Why:** A retry must not bill another attempt, and neither an old source nor a moved tag should decide what runs.

**Diagrams updated:** none. See the function build worker row in `c3-components.md`.
