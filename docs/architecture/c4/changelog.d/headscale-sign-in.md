## 2026-12-31: Headscale sign-in and access rules

Headscale and Headplane trust only the Dex on their own server. Headplane's Dex client accepts the local administrator alone; Headscale's accepts the chosen provider, or the local administrator when there is none. Setup signs in inside the server and reads the Owner back from Headplane's database before the public dashboard opens.

Dex follows addresses from a provider's discovery document. Nftables rules on the container bridge keep it to public addresses, the server's name servers and replies to Caddy and the setup. They load before Docker. The API also asks public DNS about an OpenID Connect issuer and refuses one without a public IPv4 address before it orders a server.

The API reads each network's access rule state from the server through the guest agent, after the VM's UUID check. It holds the app's lock for that, so no change starts meanwhile and a suspension waits for the answer. It shows links only while public DNS names the recorded address alone.
