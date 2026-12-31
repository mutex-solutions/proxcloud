### Fixed

- A PostgreSQL or FerretDB database whose backup schedule is removed keeps its earlier scheduled backups in the list, so they can still be restored. This needs database chart 0.8.2; update the chart of an older database before you remove its schedule.
- Object names with a percent sign, such as `100%.pdf`, can be stored and read through the object storage gateway of a managed platform (gateway chart 0.5.5). Names that contain the text `%2f`, `%5c` or `%00` are still refused.
- An upload in the console or the API that is over the bucket's quota says so. When the store is busy, as it can be just after a quota was set, the answer is 503 with the request to try again. Before, both could end in an internal error.
- A command run in a sandbox with `EXEC` no longer sees the sandbox's own access token and the address of the cluster in its environment. This needs the sandbox runtime of this release.
