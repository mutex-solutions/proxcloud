### Fixed

- **Admin API: `GET /organizations` with `member_sub` and `marker` lists only the member's organizations** (#897, refs
  #889, `internal/platform/adminapi/adminapi.go`). The marker replaced the member filter, so the pages after the first
  one also listed organizations the member is not in. A marker now applies on top of the other filters of a list: with
  `member_sub` and a marker, the page holds only the member's organizations. Checked by
  `TestOrgListMemberSubWithMarkerListsOnlyTheMembersOrgs`; not run on a lab.
