### Fixed

- **The onboarding guides now say every case in which a server gets a seed CD** (#747, refs #651, `docs/onboarding.md`,
  `docs/onboarding-with-an-agent.md`; text only). Both named only a password, user-data or metadata, and only a
  network without DHCP or seeds on an ISO. They now also name the provider's `config.metadata.vendorData`, which gives
  every server a seed, and a site with no seed URL (neither `config.metadata.url` nor `PROXCLOUD_SELF_API_BASE_URL`),
  where every seed goes on a CD, as the table under Server seeds in `docs/cloud-integration.md` says. The E2B SDK
  step of the agent guide now starts with `. ~/proxcloud-setup/env` like every other command that writes a file in
  `~/proxcloud-setup`.
