## 2026-12-31: Strict reading of the patches of coding tasks

**What changed**
- `internal/coding` reads a patch of `git diff`, applies it without tolerance, names it by a digest, and points at credentials and hidden characters in added lines. Nothing calls it yet.

**Why**
- The patch comes out of a sandbox that the portal does not trust, and a person approves it by reading it. What is read must be exactly what is written, so everything that git would not write is refused, and so is every text that is not UTF-8.

**Diagrams updated:** none.
