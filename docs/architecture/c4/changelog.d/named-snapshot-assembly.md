## 2026-12-31: bound the wait for a named snapshot replacement

**What changed:** Native and E2B creates can use the previous ready default after 60 seconds even if the replacement pod exists. After 16 minutes, a snapshot waiter or the build sync job can fail a named capture whose pod never got a node. The delete checks the pod's UID and resource version so that a concurrent assignment or replacement wins. Internal pause images are not subject to this cleanup.

**Why:** A pod waiting for a node has no running kubelet deadline. It could keep both starts and further captures waiting indefinitely.
