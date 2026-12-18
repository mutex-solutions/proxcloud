### Added

- **Managed S3 in the install settings.** The Managed services install settings now show an operator the
  `spec.objectStore` settings of an installation and save them through the existing installation PUT: the pair is
  enabled with one switch, with the site domain taken from the site's public URL (in the setup status), and an
  enabled pair that is already stored cannot be switched off here. Server problems map back onto the form fields,
  and an untouched form sends no `objectStore`, so saving other settings leaves the stored pair alone.
