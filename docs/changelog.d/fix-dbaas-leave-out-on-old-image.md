### Fixed

- **Update system image** no longer offers **Leave it out** while the instances still run the old image and Kubernetes
  reports only a digest for them. When the operator takes the update back, the indexes are built only once the instances
  run the old image again.
