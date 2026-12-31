### Fixed

- A node group label or taint that Kubernetes does not take is refused with a message at once, when a cluster is created and when its
  node groups are changed. Before, the workers were made and billed and never joined. A running group that has such a label, for example
  a value with a comma, is refused at its next edit until the label is corrected. A new cluster can no longer replace the platform's own
  node group, zone and region labels.
- An object name that the store cannot take, a download of an object that is gone, an upload into a full bucket and other requests that
  the object store refuses are answered with the reason instead of `internal.error`.
- The metadata of an object with umlauts or other special characters in its name can be changed.
- A wrong mode or number of days for object lock is named in the answer. `COMPLIANCE` is not offered, and the answer says why.
- A lifecycle rule without an id, without a number of days or with a negative one, and a CORS rule without a method or origin, with an
  unknown method or with a negative max age are refused with the reason. Before, some were saved and others answered `internal.error`.
- A downloaded object keeps its name when that has spaces, semicolons, quotes or umlauts.
- A bucket quota of 0 or below is refused. Before, it switched the quota off without a word. Remove a quota with `enabled: false`.
