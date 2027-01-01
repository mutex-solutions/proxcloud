## 2026-12-31: Access grants in the project permission decision

`rbac.Decide` can add cloud permissions from direct and group grants without
activating organization role patterns in an otherwise hidden project. The new
`access` store binds grants to the current membership and organization. Member
removal, project moves and deletion clean up the related rows in the same
transaction. Delegation and project tokens still use only rights held without
grants. No route or management switch is added.
