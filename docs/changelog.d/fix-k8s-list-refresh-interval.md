### Fixed

- Repeated Kubernetes cluster lists use cached rows while a refresh is running and for two seconds afterwards
  per project, provider and API replica. Successful configuration changes clear the local cooldown. Reading one
  cluster still checks its own provider without waiting for the interval (refs #721, #678).
