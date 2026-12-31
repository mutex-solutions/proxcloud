### Upgrade notes

- **Sandboxes with several API replicas:** pause and snapshot no sandbox while old and new API pods run side by side. They
  do not see each other's locks, and what a command on an old pod writes during the capture is not in it.

### Fixed

- Long sandbox commands no longer hold up other customers. A command, pause or snapshot of a sandbox and the long poll of
  a managed runner pool each kept one of the eight database connections that an API pod has for locks, for as long as it
  ran. Eight of them stopped server creates, project setup, public addresses, security groups and database changes on that
  pod. They now hold a renewed lease row and no connection. Commands on one sandbox still run one after the other. One that
  waits for 15 minutes gets `409`.
- A sandbox create with a control character in the name, or a NUL character in the metadata, answers 400. Before, a NUL
  character answered 500 after the sandbox was made and removed again, and could leave a runtime reference for an operator
  to recover.
- API pods and `admin-key` or `s3-meter` commands that start in the same moment no longer fail with `tuple concurrently
  updated`.
