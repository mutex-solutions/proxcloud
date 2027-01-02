### Fixed

- A project that nobody could push images into is deleted without the registry's waiting time. Since the last change, every deletion on a site with the container registry took about half an hour, also for a project that never used the registry. Only a project that somebody could push into shortly before still waits, up to 27 minutes. After an upgrade, a project deleted soon after it was in use waits as before when it had a login that can push, a build, a mirror or an image.
- While a deletion waits for uploads, the console and the API (`deletionWait`, `deletion_wait` in the Admin API) say so and until when. Charging stops at the delete, as before.
