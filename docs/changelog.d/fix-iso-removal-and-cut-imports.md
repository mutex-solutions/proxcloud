### Fixed

- A locked server, or one on a node that is down, no longer stops the removal of ISOs in other projects. Only guests that can really have the ISO hold it back, and the API log names the one in the way. The release of an ISO after an interrupted installation no longer waits for other projects' servers that use the same catalog ISO.
- The deletion of a project releases its networks and public addresses even if an ISO or an uploaded image cannot be removed yet. The project shows the operator what is in the way.
- An image import from a URL that is cut off no longer leaves the uploaded file and an unfinished VM behind for good. The sync removes them when no import can still use them, also files from earlier releases, and the deletion of a project removes them at once. A VM that an earlier release left is named in the API log with the command that removes it.
- The limit of one image import at a time per project now applies to the whole import and across API replicas.
