### Added

- **ISO media** on the customer console lists a project's installation ISOs and the provider's read-only catalog. It
  shows project disk quota and provider limits. URL imports require explicit licence consent and show an uncertain copy
  as checking, not failed. Project managers can still delete their own ISOs when the offer closes.
- When the API confirms ISO installation is available, **Create server** can boot from a ready ISO with a blank disk and
  no cloud-init credentials. Install through the graphical console, then stop the server to eject the ISO. Neither
  action enables an unqualified provider, and there is no browser file-upload control for ISOs.
