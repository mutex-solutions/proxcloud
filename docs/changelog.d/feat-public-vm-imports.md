### Added

- Platform setup, Template updates and Managed services can import public VM images from the signed catalog without a GitHub token. Before queuing an install or upgrade without a token, Managed services checks that each image it still needs is available at the release's pinned digest. Saved GitHub integrations keep working as before.
