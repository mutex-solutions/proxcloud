## 2026-12-31: The installer's chart registry is read-only for the network

**What changed:** The pod `pc-registry` (`installer/playbooks/templates/registry.yml.j2`, on the services cluster and, with `images.build`, on the management cluster) runs two registry processes on one volume. The one behind the Service and the node's loopback port only reads. The one that takes pushes listens on the pod's loopback, and stages 35 and 50 reach it through a port-forward. A NetworkPolicy admits only the namespace `argocd`, on port 5000. Stage 50 restarts ArgoCD's repository server and Redis after its push, and stage 60 reads the chart versions inside the pod instead of through the API server's proxy.

**Why:** ArgoCD installs tenant clusters and databases from this registry, and any pod of the cluster could write to it.

**Diagrams updated:** none. ArgoCD still reads from the same address.
