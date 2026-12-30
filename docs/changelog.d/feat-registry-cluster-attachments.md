### Registry: attach a Kubernetes cluster without a pull Secret

- From **Container registry → Access tokens → Use in cluster**, attach a managed cluster from the same project. Give pull access to every namespace, including future ones, or use a list of namespace names. Edit or detach from the attachment list.
- The list shows worker readiness and can repair a missing audience rule. Identity pulls require Kubernetes 1.35+ and a compatible cluster chart; existing workers may need a platform update and replacement. The existing pull Secret workflow remains available under **Other ways**.
