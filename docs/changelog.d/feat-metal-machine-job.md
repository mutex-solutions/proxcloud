### Added

- Operators can [prepare an enrolled physical server for stock](../metal-delivery.md#prepare-a-machine-for-stock) with one call. The portal records it at the install engine, connects it to the service network only, compares its serial, system ID, data MAC and disks with the enrolled ones, erases every disk, finds the same disks again and makes it available with a proof for each disk. A server that differs or fails is powered off once it was identified, isolated and quarantined with the reason; only an operator's release brings it back. The work goes on after a restart of the API.
