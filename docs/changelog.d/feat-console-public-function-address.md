### Added

- **Managed services → Settings** can set up the public function address: its domain and internal address, the upload of its wildcard certificate, and what to prepare in DNS and on the router. It shows when the platform's release has the public function proxy. Saving other settings no longer drops an address that was set through the API.

### Fixed

- An uploaded platform certificate is no longer stored when the saved domain changed during the upload. It could replace the certificate of the new domain.
