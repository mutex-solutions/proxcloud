## 2026-12-31: Site qualification for Buildpacks

The Functions executor resolves the builder and run images from the applied BOM and checks the fetch image against the existing isolation probe. The project handler checks the site's opt-in and paired registry without contacting the cluster or reserving a worker. Dispatch still checks live policy and capacity. Opting out leaves the observer available for existing attempts.
