### Upgrade notes

- **A site that updates and does nothing sees the *Certificates* page as before**, with uploads alone: it shows only what
  `GET /api/v1/project/{id}/certificate-options` offers, and that names no authority yet. DNS tokens that were stored over
  the API are listed there now, and can be deleted.

### Added

- **The customer console is ready for certificates that the portal gets and renews itself** (*Network, Certificates*):
  one form with the domain names and what has to be done to prove each domain (nothing, a Cloudflare token, or one CNAME
  record to copy), which is said before the certificate can be ordered. The row then says how far the certificate is, when
  it renews and why a renewal failed, and shows the alarms about it with what became of the mail. An uploaded certificate
  can be handed over with **Let the portal renew**, without a change of a listener. The project's DNS tokens are listed
  there with the domains they see and the ones where writing was proved
  ([guide](web/client/src/docs/content/guides/load-balancers.md#a-certificate-the-portal-gets-and-renews)).
- A listener takes a new certificate from the load balancer's own page (**New certificate**), and the unsaved changes there
  stay. At ten certificates, the most a listener takes, the page offers no further one.

### Fixed

- **A place whose state the console does not know reads *Not confirmed*.** It read as if the certificate were in service
  there. A certificate without content yet reads *Not issued yet*, not *Expired*.
