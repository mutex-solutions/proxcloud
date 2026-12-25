### Upgrade notes

- **A site that updates and does nothing has the same access as before.** What changes here is in services that are
  new in v0.18.0, with one exception: when an owner requires single sign-on and the old tokens of the members cannot be
  deleted, the rule stays off and he gets an error. No setting is needed. In an organization that requires single
  sign-on already, the registry tokens that its people make do not work.
- An API replica may open eight more database connections, for the locks of DNS zones. It opens them when it needs them,
  for changes and for the jobs that look after the records, and keeps them for a while. With several replicas, see
  [Pool size](docs/configuration.md) for the limit of the server.

### Changed

- **`POST /api/v1/project/{id}/certificates/check` takes 20 requests a minute for a project**, over all API replicas,
  and answers `429` past that. The list of certificates uses what the public DNS said within the last 20 seconds.
  Reading the list again and again made the portal ask the public resolvers for every name each time, and a check asks
  Cloudflare with the site's token too. The console asks for a check six times a minute.
- **`POST /api/v1/project/{id}/dns-lookup` asks the public resolvers only.** On a site whose DNS provider names a
  resolver of its own network, everybody who may read a project could read names and addresses of that network. Proofs
  and certificates still use the resolvers of the provider, also for a test domain that only your network knows.

### Fixed

- **Registry tokens follow the organization's single sign-on** (`internal/platform/project/registry_tokens.go`). With
  single sign-on required, an API token of a member was refused and a registry token went on. Both are now refused,
  and deleted when the organization turns the rule on and when it removes the member. The logins of clusters and
  functions belong to nobody and go on, and so do the tokens of the break-glass owners.
- **Single sign-on is not required while old tokens are left** (`internal/platform/sso/service.go`). When the API or
  registry tokens could not be deleted, the rule was on all the same and the error was only in the log, so the tokens
  would have worked again once the rule was lifted. Now both happen or neither, and the owner is told.
- **One project's DNS changes no longer make another one's fail** (`internal/cloud/dnsnames/engine.go`). All projects
  shared four places in an API replica, so a script that changed ten domains at a time had the others answered `409`.
  One project now leaves a place free for the others, its certificate proofs in the site's zone included. A PowerDNS
  server that hangs does not hold up edits and proofs at Cloudflare, nor the other way round, also when one certificate
  has names on both sides. The job that looks after the records is one for each.
- **Test connection of a PowerDNS provider asks its resolvers for a public name** and warns when one has no answer. A
  name server for its own domains in `ownershipResolvers` refuses such questions, and only the customer read that no
  DNS resolver answered.
