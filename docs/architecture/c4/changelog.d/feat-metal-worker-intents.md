## 2026-12-31: Metal worker intent fences

PostgreSQL stores a never-joined worker planning intent, unique per active lease and per active Kubernetes provider/cluster name. The Metal return writer checks under the lease lock; the Kamaji Application mutation, replacement and pruning paths check under their existing Application lock before changing resources. These checks do not depend on the operator route flag. The writer requires an exact local lifecycle receipt as well as the locked capacity preflight. No CAPI Machine or credential represents a physical worker.
