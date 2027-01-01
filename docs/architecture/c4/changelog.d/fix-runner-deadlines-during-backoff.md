## 2026-12-31: Preserve runner deadlines during GitHub backoff

- A provider retry delay extends a shared PostgreSQL deadline for the installation and is checked under the listener lease before GitHub-bound work. A shorter delay cannot replace a longer one.
- During that hold, the bounded controller still schedules local deadline and removal work. It uses the existing VM lease and provider identity checks, without booting or contacting GitHub. A registration that cannot be confirmed continues to hold its slot and address.
