### Added

- Projects that an operator allows can [install a rented physical server from their own ISO](../metal-iso.md). The installer must run unattended: there is no console. The ISO comes from a browser upload of the last 24 hours or from a URL with its SHA-256. The installer reports its end by a one-time URL, or the customer does. Operators turn it on with `rental.isoBaseURL` in the Metal site file and `iso` in the project's limit; the chart of the Ironic package has `isoServer` for the network policy. Not yet tried on real management controllers.
