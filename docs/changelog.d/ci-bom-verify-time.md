### Changed

- **CI:** the check of the platform's pinned versions may take 30 minutes instead of 15. It reads every kept version list,
  one more with each release, and a slower runner was cut off near the end of a check that had found nothing wrong.
