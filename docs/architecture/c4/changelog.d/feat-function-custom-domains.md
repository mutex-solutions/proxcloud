## 2026-12-31: Public function edge and custom domains

**What changed:**

- **Edge.** The opt-in sandbox chart runs two replicas of a public function proxy on separate protected system nodes, behind a MetalLB Service that keeps client addresses. Public and private proxies have separate identities, selectors and credentials. The public proxy reaches only the shared Kubernetes API, DNS, the configured portal HTTPS endpoint and public-marked function pods.
- **Installation.** The platform runner provisions the wildcard and wake Secrets and creates the domain snapshot Secret once. It records the edge in `config.sandbox.functions.publicEdge` of the sandbox provider only after it verified the rollout and TLS at the VIP; the provider API never accepts that key from an operator. Withdrawal, a provider deletion or move and the admission of a domain take one PostgreSQL lock per provider. A new edge is recorded only while no custom domain at any provider is in its zone; that step and the admission of a domain exclude each other by a second lock.
- **Domains.** The project service stores bindings in `function_domains`, with one claim per hostname across providers. Its routes read and write that record only. Function deletion marks the binding in the same transaction; project teardown waits for retirement before it removes DNS and certificate resources.
- **Reconciliation.** A minute maintenance job is the only caller of DNS, the certificate service and the cluster. Under a lease per provider it refreshes the CNAME proof and patches the bounded TLS snapshot, which the public edge can only read. The certificate service owns issuance, renewal and DNS-01 cleanup. A retiring name stays reserved until the last snapshot with it has expired.

**Why:** A request must not wait for an outside service, a draft must not block another project, and a failed cleanup or an edge that cannot be reached must not leave a domain in service or a name reserved for ever.

**Diagrams updated:** none.
