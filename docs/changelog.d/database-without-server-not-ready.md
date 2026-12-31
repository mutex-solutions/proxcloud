### Fixed

- A new database or Kubernetes cluster whose chart the platform could not load was shown as ready, with no address and
  nothing behind it. It now stays in progress, and a database says that the platform tries again.
- When the platform behind managed databases or Kubernetes does not answer, a delete or another action answers `503` with
  a sentence to try again, instead of `500 internal.error`.
- A new server does not restart while it installs its first updates. The message after such a reboot and the server
  guide now say so, and the guide warns against **Hard reboot** in these minutes.
