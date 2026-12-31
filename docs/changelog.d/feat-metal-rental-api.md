### Added

- Customers of approved projects can [rent physical servers themselves](../api.md#physical-servers): see the offers with their price, order with a host name, image, network and SSH key, follow the installation, switch the server on and off, reboot it and return it. An order takes the machine, its address and the installation together or not at all, and a repeat with the same `Idempotency-Key` never makes a second one. Operators turn it on with [`PROXCLOUD_METAL_ORDER_ENABLED`](../metal-delivery.md#self-service-for-customers); it is off by default.
- A rented physical server of a [suspended project](../metal-delivery.md#power-and-suspension) loses its network and is asked once to shut down. When the project is active again, it gets its network back and is started, unless its customer had switched it off.

### Fixed

- The network port of a delivered rental is now watched until its return. A change made in Proxmox closes it and ends the charge.
