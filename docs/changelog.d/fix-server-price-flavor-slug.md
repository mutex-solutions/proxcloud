### Fixed

- The price on the page to create a server now includes price rules that filter on `instance_type`. The page sent the display name of the flavor instead of its slug, which is what the bill uses, so a rule for one flavor was left out when the two differ.
