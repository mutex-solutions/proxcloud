### Added

- **Functions: an egress policy of each function's own where the cluster allows it** (#770,
  `internal/platform/project/cloud_function_egress.go`, `cloud_function{,_deploy}.go`, `internal/cloud/function`,
  `internal/cloud/sandbox/network.go`). Each function gets the CiliumNetworkPolicy `<function id>-egress` in
  `fn-<project>`, owned by its Deployment and selecting `proxcloud.io/function-id`: DNS and the internet, the same
  as the site-wide allow, so nothing is cut. It is written before the Deployment on every create and deploy, and by
  the deploy sync for functions made before; the record then holds `egressPolicyAt`. A refused write fails the
  create or the update, with nothing of the function written. Where the cluster answers 403 (the function role of
  sandbox chart 0.2.x on a shared cluster), functions are created and updated without a policy as before, and the
  portal asks again after a minute. On a cluster of the provider's own the portal already holds the right, so
  policies are written there from this release on. `BuildEgressPolicy` takes the selector label and the owner; a
  sandbox's policy renders byte for byte as before. Rules of a member's own for a function are not offered: the
  policy allows what the site-wide allow does.
