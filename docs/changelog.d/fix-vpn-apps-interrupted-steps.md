### Fixed

- Settings, repairs and replaced DNS records of a VPN app are no longer refused with "This app is being changed" while its page reads the state of the VPN. The change waits for the read.
- A public address that could not be attached to a new Headscale server no longer leaves the server without its private address filter. **Try again** continues on the same server, and restores the filter when it is lost already. A filter that somebody changed in Proxmox is not overwritten any more: the step is refused until the other entries are removed.
- Deleting an app removes its last records together. An interrupted delete can no longer leave a VPN that the console does not show and that still blocks changes of its networks.
- A Tailscale router can be signed in after a failed settings or network change. Before, the console hid the button until a repair succeeded.
- The audit log names the system for the event that a Tailscale router joined, and no longer the person who opened its page first.
- The app page disables settings, repairs, replaced DNS records and updates for people who cannot make them, and names the missing permission. `GET /project/{id}/apps/{rid}` has the new fields `needsApiAccess` and `updateNeedsApiAccess`.
- A subnet that would put a VPN above its limit of 64 subnets is refused when it is added, also right after a change that the portal could not record. Before, the VPN could not be repaired or changed any more.
- The guide for a downgrade says how to repair a Tailscale router on a network with DHCP that lost a subnet in the meantime.
