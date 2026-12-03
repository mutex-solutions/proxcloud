### Fixed

- **Proxmox: a server create grows a root disk that is a part of a GiB short of the size asked for** (#636, refs
  #583, `internal/cloud/pve/write.go`). Since #583 the create skips the grow when the template's disk is already as
  large as asked, and it compared the disk's size rounded up to whole GiB, the rounding billing uses. A template disk
  of `size=3584M` counted as 4 GiB, so a 4 GiB request was not grown and the server got 3.5 GiB while it was reported
  and billed as 4 GiB. The create now compares the sizes in bytes, as a resize does; a disk whose size cannot be read
  is grown as before #583, and a size too large to count in bytes fails the create, as Proxmox refused it before. Checked against a fake Proxmox API: a `3584M` template disk with a 4 GiB request is grown
  to `4G` (the test fails on the previous `main`), and a `20480M` disk with a 20 GiB request is left. Not verified on
  a lab.
