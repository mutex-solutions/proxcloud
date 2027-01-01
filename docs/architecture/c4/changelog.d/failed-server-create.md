## 2026-12-31: Recover private addresses after a failed server create

A server create job can miss the end of a VM destroy. The job and the full sync now use `VMGone` before
returning the failed build's `net0` allocation. The sync checks the live or archived error row after the
build grace period. Both paths match the create's row ID, VM number and exact allocation, so another
server that took the number keeps its address. See the server create sequence in `c4-code.md`.
