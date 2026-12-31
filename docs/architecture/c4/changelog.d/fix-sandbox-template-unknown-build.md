## 2026-12-31: end a template attempt whose outcome stays unknown

**What changed:** An UNKNOWN build or import counts as settled for template deletion and project teardown when its worker is absent or terminal past the longest build time, or when it ended without a digest. The rows in `registry_pin` stay UNKNOWN or PENDING after the template record is gone. A lost import releases the tag on its ordinary source. Project teardown no longer fails on the hold of physical registry deletion.

**Why:** Nothing could move an attempt out of UNKNOWN, so one lost worker kept a project for ever. A project deletion that waits for a registry deletion that the code always refuses can never end.
