### Fixed

- The Kamaji controller reuses its pinned image when the node has it, so a Docker Hub rate limit no longer blocks a restart there. The platform upgrade replaces only the controller pod for this change. When a component cannot pull an image, the waiting stage names the image and the pull error. See #1304.
