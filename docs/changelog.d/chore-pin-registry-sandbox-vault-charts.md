### Changed

- The platform release moves to registry chart 0.3.0 and sandbox chart 0.3.2, and has the Vault chart 0.5.0 as an optional component. After the platform upgrade you can switch on registry mirrors, clean-up rules, image reports and function builds, and prepare a Vault. All of them stay off until you do, except the default clean-up rule of a new mirror.
- In the upgrade from 0.19.x the single registry pod restarts: retry pushes and pulls. On the sandbox machines the `node-setup` pods are replaced, one machine at a time, and the agent-sandbox controller restarts. The proxy keeps its connections, and running sandboxes and functions stay. A platform without a registry, sandboxes or Vault gets nothing of these charts.
