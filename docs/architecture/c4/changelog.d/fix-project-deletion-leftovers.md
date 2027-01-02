## 2026-12-31: a project's deletion reads its databases and clusters from their cluster

`TeardownProject` reconciles each attached database and Kubernetes provider before it reads the rows, so an Application of a create that
was cut gets its row and is deleted like the others. `RemoveProjectNamespace` of both packages is an error while an Application of
its provider is left, which keeps the project in deletion. The orphan sweeps name Applications whose project is deleted or unknown and
change nothing. `RotateKey` of the object stores takes the function that stores the new pair, and Ceph RGW calls it before the old keys go.
