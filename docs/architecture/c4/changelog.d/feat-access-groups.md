## 2026-12-31: Routes for groups of organization members

`project/access_groups.go` serves `/organizations/{id}/groups` and the people of
a group. It is in `project` because adding a person gives them every grant of
the group, and only the project policy can check the ones at a project. Each
change holds the organization lock, asks for the actor's right again and commits
its audit event in the same transaction.
