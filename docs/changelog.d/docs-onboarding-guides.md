### Added

- **Onboarding guides for v0.13.0, by clicks and by an agent** (#649, `docs/onboarding.md`,
  `docs/onboarding-with-an-agent.md`, `docs/README.md`; no product code). `onboarding.md` is the written form of the
  onboarding video: a fresh v0.13.0 Compose install on one Proxmox VE node through the operator console, the
  managed-services install with the Homelab preset, sandboxes and functions, then a customer's server, Kubernetes
  cluster, database, sandbox (console and E2B SDK) and function, and the bill they make. Each chapter says what to
  click, what you see and how long it took on our site, with the problems met on the way, and the note for a network
  that answers DNS itself (`--acme-dns-disable-ans-checks`, and what to do on v0.13.0, which lacks it). The video
  link is a placeholder until it is published. `onboarding-with-an-agent.md` is the same path for a coding agent:
  who does what, secrets in mode-600 files and never in the chat, the operator calls signed with an Admin API key
  (`curl --aws-sigv4`), the routes the v0.13.0 consoles send for each step and the check after it, the customer
  steps through the MCP tools, a "never" list, our timings and a prompt to start from. The sequence was not run end
  to end through the API; the guide says so.
