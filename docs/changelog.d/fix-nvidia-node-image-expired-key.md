### Fixed

- **Add NVIDIA driver** works again for Kubernetes node images. It failed from 2026-12-29 with "pkgs.k8s.io ... is not signed", because the package key in the published node images expired that day.
