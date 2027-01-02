### Fixed

- App installs, updates and repairs now wait for a suspended server to resume. A backup can delay a run by up to two hours without using up the time for its steps.
- After a database restore, the services sync can reconnect an app to its existing addresses. If a different server takes the same VM number, retained addresses no longer appear under that server or cause its public traffic to be counted twice.
- On an app server's **Network** tab, you can now manage the reverse name of its public IP when offered. The app still controls the network attachment.
