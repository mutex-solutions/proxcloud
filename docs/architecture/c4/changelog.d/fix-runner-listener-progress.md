## 2026-12-31: Keep runner VM progress independent of long polls

The listener uses opening statistics without advancing the cursor and shortens receives during VM work. Retired slots retain runner and scale-set identity for delayed job events; a drain reads through the queue before pausing.

**Diagrams updated:** none.
