### Upgrade notes

- **Move the functions on images of the platform's own registry to other images before you go back to v0.17.** That release
  cannot answer the registry's question who may pull, so nothing can pull from it any more: a start of such a function on a
  machine without the image fails, and so does its next deployment. No other function is concerned.

### Added

- **A function can run an image of its project's container registry, without credentials**
  (`internal/platform/project/cloud_function_registry.go`). In the customer console: **Functions → New function → From my
  registry**; over the API: the image's name, without `registryAuth`. The tag is turned into the digest it names, so every start
  and every rollback runs the same image. The platform pulls it with a login of that one function, and a machine that has the
  image starts it without asking the registry. Each deployment that serves, served or is rolled out keeps its image with a
  tag of its own, `proxcloud-<deployment id>`, for as long as it is listed. Another project's image is refused
  ([details](docs/managed-functions.md#images-of-the-projects-own-registry)).
- **Changing from a registry with a login keeps that login until the new deployment works**, in the function and on the
  cluster.
- **Deployments that fail one after the other no longer pile up in a function's list**: it holds the ten newest and the one
  that serves, whatever they came to. Before, the older ones went only after a deployment that could be started. The one that a
  rollback goes back to stays until the next deployment, so a rollback that failed can be sent again.
- A deployment that serves is billed at its own size from that moment, also when what follows takes longer.
- `GET /api/v1/project/{id}/registry` says in `functions` whether functions can run its images, and a deployment on one has
  `registryId`.
- **A site that updates has nothing to do, and its functions run on as they are.** No release offers the registry yet. Without one, functions are given the same
  Deployments, Secrets and policies as before, no instance is replaced, and no setting or Proxmox permission is needed.
