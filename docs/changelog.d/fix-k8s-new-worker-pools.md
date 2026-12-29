### Fixed

- A new Kubernetes worker joins the load balancer's pools after 15 seconds if another worker can serve meanwhile. Before, some connections during a rolling upgrade went to a worker whose node ports did not answer yet and waited two seconds. Update both the portal and the cluster's controller to get this. See #1508.
