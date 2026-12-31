### Added

- A rented physical server with GPU cards is [delivered and charged only after its cards were checked](../metal-delivery.md#gpu-machines). The order needs an image with `gpu: true` in the site file, the installation finds the recorded cards again, and after the first boot the job waits up to 24 hours for an operator's comparison in which every card passes. An older comparison does not count. GPU comparisons now use the BIOS version of the last reading and give a result for each card also when the BIOS cannot be compared.
