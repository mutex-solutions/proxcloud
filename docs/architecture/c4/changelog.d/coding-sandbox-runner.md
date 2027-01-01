## 2026-12-31: Run a coding task turn in a disposable sandbox

**What changed:** `internal/coding` builds sandbox exec commands for a fixed repository commit, an optional saved patch and one time-limited command. It reads the closing event and collects the change against the base commit using a separate Git directory and index.

**Why:** The checkout can change or lose its Git metadata. The runner keeps the base objects outside it and passes credentials and the prompt through stdin, not the exec command line. Only the fetch receives the repository token.

**Diagrams updated:** None. The package has no caller or public endpoint yet.
