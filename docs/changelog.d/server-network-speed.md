### Added

- Operators can set a Proxmox flavor's network speed in the admin console or API, or override it for one server. The limit applies per card and per direction, including on load balancers and Kubernetes workers. Existing servers follow changes at the next eligible sync without restarting. Flavors with no setting leave manual rates alone, and billing rates are unchanged.
- Customers see the offered limit when choosing a flavor and the speed in force on server details. The Terraform provider and CLI have not been verified for speed display.
- The admin console shows how many servers still have to follow a changed speed. A `PUT` to a flavor with a speed that was deleted meanwhile is refused with `404`, so its servers keep their limit; `POST` adds the flavor again.
