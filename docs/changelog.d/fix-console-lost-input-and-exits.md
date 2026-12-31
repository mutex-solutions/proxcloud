### Fixed

- **Protected tags** under **Container registry → Life cycle** takes a comma as you type. Before, it disappeared, so `v*` and `stable` became one pattern and both tags lost their protection. Look at the field in policies that you edited by typing.
- A startup plugin of MariaDB or an option of PostgreSQL that does not come up can be switched off under **Cluster settings** while the database is not ready. Before, the button stayed disabled, and the API refused it for `pg_cron` with a scheduler database other than `app`. A MariaDB profile that failed now reads **Failed**, not **Pending**.
- A function built from GitHub keeps its **Builds** tab when the project's connection to the repository is gone. Its builds, the reason and **Disconnect source** stay in reach.
- The Managed Vault page keeps what you typed, and a credential that is shown once, when your sign-in is renewed in the background every few minutes. A sign-out, another user or another session still clears it.
- The GitHub runners page lists the pools of the project also when no organization is connected any more, so that they can be drained and deleted. They hold quota until then.
