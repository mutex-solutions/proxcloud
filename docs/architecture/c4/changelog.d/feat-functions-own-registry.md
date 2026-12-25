## 2026-12-25: functions pull from the container registry of their project

**What changed**
- Component "Functions, portal side", new file `internal/platform/project/cloud_function_registry.go`: an image of the
  project's own registry is deployed by the digest its tag names, pulled with a login derived for that one function, and
  kept by a tag of the deployment's own.
- New use of the relation from the portal to the container registry: it writes. A pass of the kind `portal` with `push`
  puts the tag `proxcloud-<deployment id>` on an image that is there. No layer is sent.
- The sandbox machines hold one more Secret for such a function, `<id>-platform-registry`. It pulls the images of its
  project and ends with the function's record.
- The job `registryUsage` also takes the tags of deployments away that failed or are no longer listed.
- A settled deployment is brought in line with its function by one caller at a time, by a mark with an
  expiry on the function's record (`finishingUntil`).

**Why**
- The registry deletes an image without a tag, and a customer's tag moves with the next push. Without a tag of its own a
  rollback or a cold start could find its image gone.
- The customer's credentials stay in a Secret of their own, so that the deployment that serves can start again while the
  other one rolls out.

**Diagrams updated:** none. c2-containers.md (trust boundaries), c3-components.md (row "Functions, portal side").
