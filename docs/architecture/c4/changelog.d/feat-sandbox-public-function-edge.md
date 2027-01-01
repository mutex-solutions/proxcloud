## 2026-12-31: Isolate the public function edge

The opt-in sandbox chart uses two replicas on separate protected system nodes and a client-IP-preserving MetalLB Service. Public and private proxies have separate identities, selectors and credentials. The public proxy reaches only the shared Kubernetes API, DNS, the configured portal HTTPS endpoint and public-marked function pods. For customer ACME certificates, the portal can read and patch one named Opaque snapshot Secret and the public edge can only read it. The chart does not create that Secret or enable provider admission.
