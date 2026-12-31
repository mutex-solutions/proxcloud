### Added

- Customers can [rent physical servers with GPUs](../metal-gpu-profiles.md#rent-out-machines-with-gpus). The operator gives a class of the site file its GPU model and count, and optionally a profile that the cards must match. An order takes only a machine whose recorded cards fit, and needs an image with `gpu: true`. The cards count once in the project's [GPU quota](../gpu-quota-claims.md), together with those of virtual servers and clusters, from the order until the returned machine is erased. The price preview and the bill line carry the model and the number of cards.

### Changed

- `reserved` in the GPU quota usage of a project now includes the cards of physical servers that are being installed or erased.

### Fixed

- A physical server in which the preparation saw a GPU that nobody has recorded is no longer rented as a server without GPUs.
