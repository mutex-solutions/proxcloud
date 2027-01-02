### Fixed

- **Clearing the site zone could leave names of apps behind.** An operator could clear or move the site zone of a `dns-hosted` provider, or
  delete the provider, while one-click apps still had names in it. Nothing could take those records out afterwards. The save is now
  refused with the name of such an app until the app is deleted and its record is gone. A second provider for the same domain lets it pass
  only if its token has proved that it can write the zone. The cloud integration guide says what to do when the domain has left Cloudflare.
- **A project or organization quota with a fraction** was saved and then made the **Configuration** page and the exchange of workload
  tokens fail. The page and the API now take whole numbers of 0 or more only. A fraction that is stored already is shown on
  the page, to be corrected there, and stops neither of the two any more. The API also refuses other values of the wrong type
  in the platform configuration and its regions, and stores nothing then.
- **A save of the platform configuration could turn switches back** that another operator had changed since the page was opened. The
  switches for access grants, workload identity and the version shown to customers are now sent only when they were changed on the page.
- **A second public network inside the block of a reverse zone** could be switched on for reverse names, or moved there, and then offered names
  that the portal did not publish by itself. Both are now refused, with the zone and its network named. Addresses that a network has in such a
  zone already can stay, and no more can be added.
