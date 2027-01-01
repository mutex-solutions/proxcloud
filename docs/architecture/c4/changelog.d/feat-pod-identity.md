## 2026-12-31: Pods exchange their identity for project tokens

`POST /api/v1/iam/token` is a new public route of the API. It takes a pod's Kubernetes token, checks its audience and subject against a row of `workload_rules`, and lets the managed cluster that the row names confirm it with a `TokenReview` over the pinned connection the portal already has. The project token is a normal row of `access_tokens` for one hour, written with the audit event under the lock of the project. Rules go with their account and project, and with a move to another organization.
