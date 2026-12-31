## 2026-12-31: Verify security group rules on project detail reads

**What changed:** The project handler checks the provider binding and reads the group's ownership alias before and after reading its rules. Only the response copy carries the readback marker. Lists and the sync writer are unchanged.

**Why:** A rule write can succeed without updating the portal cache. Returning that cache without a freshness signal could lead a client to add the same rule again. This read does not lock out competing writers or attest to packet enforcement.
