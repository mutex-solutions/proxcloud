### Fixed

- **Two replacements of the seed credential at once no longer destroy it.** Before, a double click or a retry could
  delete the token Secret that ProxCloud had just stored, and nothing in the console brought the access back. Now one
  replacement runs at a time for an installation, over all API replicas; a second call answers `409
  seed_credential_rotating` and changes nothing. A call deletes only the Secrets it made or listed, never the one that is
  stored, and one that was interrupted leaves a stored credential that works.
- **A seed that refuses the stored credential can be brought back.** The errors of the seed buttons name the missing
  token Secret, and the managed services guide has the steps, also for a seed or a ProxCloud database that was restored
  from before the last replacement.
