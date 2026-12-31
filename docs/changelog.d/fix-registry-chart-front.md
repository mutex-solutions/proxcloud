### Fixed

- **Registry chart 0.3.2 has the mirror worker of this release.** A slow or silent upstream registry no longer holds a copy slot of
  all projects for up to an hour: the copy ends after a minute without data, or when it stays under 128 KiB a second on average after
  a grace of three minutes. The move to this chart restarts the single registry pod. Pushes and pulls fail until it is back; open
  transfers have up to 20 seconds to finish. Repeat what was cut. Where mirrors are on, their worker restarts too, and a copy that is
  under way starts again with the next pull. Images stay, and running containers go on. The upgrade plan says so. No platform release
  pins this chart yet.
