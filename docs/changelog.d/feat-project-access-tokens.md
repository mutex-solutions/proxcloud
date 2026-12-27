### Added

- **Limit an API token to one project.** A signed-in customer can [create, list and revoke project tokens](docs/api.md#project-tokens) for scripts and MCP tools. Choose `read`, `manage` or `full` and an expiry. Even `full` cannot open another project or issue another token.

### Upgrade notes

- Personal tokens keep their rights and expiry dates. Older API versions reject the new `pct_` tokens. Wait for the API rollout to finish before using them. `PROXCLOUD_PROJECT_TOKEN_MAX_DAYS` limits new tokens to 365 days by default; `0` stops creation without revoking existing tokens.
