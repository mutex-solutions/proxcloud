## 2026-12-31: Two build methods in the function build pod

**What changed:** The component list names the two ways a function source is built, Kaniko and the Buildpacks creator, and the trust boundaries have a row for the function build pod: what it reaches and which container holds which credential.

**Why:** A site can now offer builds without a Dockerfile, and a reader must see that they share the pod, the network rules and the credentials of Dockerfile builds.

**Diagrams updated:** None. No container or connection between services is new.
