## 2026-12-30: Platform component waits report every pull failure

**What changed:** The platform's component wait diagnostics include `InvalidImageName` and `ErrImageNeverPull` alongside `ErrImagePull` and `ImagePullBackOff` when naming a pod, its image and the waiting reason.

**Why:** A pod whose image reference is invalid or whose pull policy prevents pulling previously left the run's wait without the image or reason. See #1304.

**Diagrams updated:** None.
