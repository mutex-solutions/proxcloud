## 2026-12-31: Reload storage and autoscaler clients on certificate renewal

Cluster chart 0.3.7 adds a native `kubeconfig-reload` sidecar to the services-side CSI and cluster autoscaler pods. Their clients read inline certificate data once. The sidecar checks the projected Secret every 30 seconds and uses the platform image's `kubectl config view` locally to identify the current client certificate. Only its digest survives a sidecar restart, in a memory-backed volume.

On a new certificate the sidecar signals the processes with the matching `--kubeconfig` argument in the pod's shared process namespace. The kubelet restarts those containers. This requires no API write, extra RBAC or coordination between portal replicas. The load balancer controller still reloads its own client and watches.
