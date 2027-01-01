### Added

- `GET`, `POST` and `DELETE /api/v1/project/{id}/functions/{fn}/domain` read, add and remove the custom domain of a
  public function. The answer has a status, a reason code and the CNAME to create. Adding needs
  `project:cloud_resource:api_access` besides `project:cloud_resource:manage`. The project's service list shows
  `functions.publicDomain` and `functions.customDomains` only where the operator offers them to that project.
