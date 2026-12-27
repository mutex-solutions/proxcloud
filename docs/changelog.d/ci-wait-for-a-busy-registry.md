### Changed

- **CI waits longer for a registry that is too busy** (`.github/scripts/bom_verify.py`). An answer `429` is tried again
  after 20, 40, 60 and 60 seconds instead of 2 and 4. The version check failed when Amazon's public registry limited
  the address that hosted runners share. Its report now shows the whole error.
