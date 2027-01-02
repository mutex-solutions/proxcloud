### Added

- **Coding tasks.** In a project that the operator names, **Platform > Coding tasks** lets a coding agent (Claude Code, Codex or OpenCode) change a copy of a GitHub repository. The customer connects GitHub, stores an API key of a model vendor and writes the task. Each run works in a disposable sandbox of the project, which is billed like any other and deleted afterwards. The customer reads the change with its warnings, downloads it, sends a follow-up, or has the portal open a draft pull request on a new branch. Nothing reaches GitHub before that, and nothing is merged.
- The same is in the API under [`/api/v1/project/{id}/coding`](docs/api.md#coding-tasks), for a sign-in or a personal access token.
- Off until the operator registers the GitHub App for agents and sets `PROXCLOUD_CODING_PROJECTS` (Compose: `CODING_PROJECTS`) to project IDs or `*`. [A page for operators](docs/coding-tasks.md) says how to switch it on and off, what is kept where, and what to look at when a run hangs. Customers have a guide in the console (**Docs > Guides > Coding tasks**).
- Customers need an API key of the vendor. Sign-in tokens are refused.
- The sandbox template `dsh` (DeepSeek Harness) is built with the other built-in templates. It is not offered until its image is pinned in a release.
- `test/agents/coding_lab.py` checks coding tasks on a running site, with real agents and a real repository ([how](docs/testing.md#the-drill-of-coding-tasks)).
