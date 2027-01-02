### Fixed

- A sandbox snapshot is ready and billed in one step. Before, a restart or a lost database connection at that moment left a stored snapshot that was never billed, or billed at its old size. Such snapshots are billed from now on, not for the time before.
- Images made from servers have two workers of their own in each API process. Many images of large servers no longer keep new servers, load balancers and apps of other projects waiting.
- An ISO that was attached to a server is free again when the server was removed in Proxmox, or when the API stopped in the middle of its delete. Before, the ISO could not be deleted, counted against quota and bill, and the deletion of its project did not end.
- A function build that runs while its project is suspended and resumed is not billed for the time of the suspension, also over the end of a month.
- When the API stops in the middle of a payer's resume, its projects without servers come back too, at the next suspension pass. Before, a project with only functions stayed disabled until someone opened it. A project that an operator disabled stays disabled.
