### Added

- Public addresses and custom domains for functions, on shared sandboxes. They are off until an operator sets them up, and a site that upgrades sees no change.
  - **For operators:** **Managed services → Settings** sets up a public function address: its domain and internal address, the upload of its wildcard certificate, and what to prepare in DNS and on the router. Apply builds a second proxy with two replicas and with an IPv4 address, network policies and a token of its own; the private proxy stays as it is. It needs sandbox chart 0.3.4 or later in the platform's BOM. A domain that covers a custom domain already in service is refused.
  - The sandbox provider's page then shows **Public function access** and its project list. Switching it on requires two public proxy replicas that reported recently and a price rule for functions. A provider with public access on, or with custom domains left, cannot be deleted or moved to another cluster, and a move leaves the public address behind.
  - **For project members:** the function's details page configures public access and manages one custom HTTPS domain for each function. It shows the CNAME to create, the state of the certificate and how to remove the domain. The portal checks the CNAME, and gets and renews the certificate. The function's own URL never changes. A removed name is free again after about 15 minutes.
  - **In the API:** `GET`, `POST` and `DELETE /api/v1/project/{id}/functions/{fn}/domain` read, add and remove the domain. Adding needs `project:cloud_resource:api_access` besides `project:cloud_resource:manage`. The project's service list shows `functions.publicDomain` and `functions.customDomains` only where the operator offers them to that project.

### Fixed

- The public function proxy sends requests only to instances that carry the public mark themselves, also while a function that was just made public is still being updated. A request whose client is slow to send its body or to read the answer now ends too when its function loses the mark, and no longer keeps the function awake.
- A client that closes its sending side while its request to a function is looked up or waits for an instance no longer gets an empty `200` for a request that no instance received. The public and the private proxy close the connection.
- An uploaded platform certificate is no longer stored when the saved domain changed during the upload. It could replace the certificate of the new domain.
