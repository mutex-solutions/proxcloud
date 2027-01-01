### Fixed

- IPv6 entries in a Proxmox provider's blocked networks no longer prevent app installs, sandbox firewall updates or tenant network isolation. IPv4 rules use the IPv4 entries only.
- **Try again** on an app now waits for a recent server request to settle instead of sending you to support when the clone returned no VM number.
- An interrupted server create could leave a replacement with two private addresses or keep a network's only gateway address reserved. The create job or a later sync returns the old address once it proves the original VM is gone.
- The API level table now lists project apps, `APP` orders and `data.createFailure` at level 13. Check `GET /api/v1/project/{id}/apps` for availability.
- **Before returning to v0.19.1**, keep the gateway rules on every node and do not attach or detach public addresses on customer gateways. The older version can block forwarded traffic. After returning to v0.20, stop and start affected gateways through the portal.
