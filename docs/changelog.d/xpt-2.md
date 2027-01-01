### Added

- The API can keep the reverse name (PTR record) of a public IPv4 address. `GET /api/v1/project/{id}/public-addresses` lists the
  addresses of a project with what holds each of them, and `PUT` and `DELETE .../{serviceId}/{ip}/reverse` set a name and take it out.
  The name has to point at the address first. It is taken out when the address is released or the project is deleted. Project tokens can
  use these routes. Every network has this switched off, so nothing changes for a site yet. The API level is now 13.
