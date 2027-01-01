## 2026-12-31: Check shared cluster state before skipping work

The API checks the live TenantControlPlane under the Application lock before accepting a Kubernetes upgrade. Autoscaler resume checks discard local observations older than the locked Application's values change.

Cluster load balancers store the settled state digest on the shared row. A replica can skip an apply only when the row agrees with its local cache. A changed state clears the digest before the appliance pushes. The controller reloads the projected tenant kubeconfig and replaces its watches on renewal.
