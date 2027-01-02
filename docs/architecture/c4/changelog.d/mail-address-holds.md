## 2026-12-31: Hold released mail app addresses for DNS

Public IPAM converts a released mail app allocation into an unbilled pool hold in the same transaction.
The hold survives app and project teardown. The mail address journal retains the allocation generation and
DNS names for the sweep, which clears holds after 24 hours of clear checks. Project quota includes its
holds until they are freed.
