### Fixed

- **The preview of a PDF template could show files of the API container.** A template can no longer include another
  file: such a tag is refused with `400`. The preview also refuses sections or dotted names nested deeper than 4 levels
  and a result above 32 MiB, instead of rendering without a limit. The two default templates are not affected.
- **Answers of the PDF template and price plan clone routes could hold the text of a database error.** They now say
  `internal.error`, and the error is in the API log. A new name with a character that cannot be stored answers `400`.
  A job or project sync that an operator starts still answers with its error, which is now logged too.
- **A read-only personal API token could download the kubeconfigs of the managed services' own clusters** when its owner
  is an operator with that right and the site has no separate sign-in for operators. Both downloads now answer `401`
  for a read-only token, like the other reads that return a credential.
- The proxy in front of sandboxes and functions, and the storage gateway of Kubernetes clusters, take at most 64 KiB of
  request headers and answer `431` above that. The storage gateway cuts long values of a refused call to 512 bytes in
  the log and the audit log.
