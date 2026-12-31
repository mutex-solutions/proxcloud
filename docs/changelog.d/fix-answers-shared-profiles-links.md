### Fixed

- **Costs of a project that another organization pays for.** The cost overview (`cost-info`) shows the project's own costs. There and in search, the billing profile's balance, credits, amounts owed, total costs and bills are shown only to members who may read them in the organization that owns the profile. Unchanged: the project's billing summary still shows the profile's details, balance, credits and usage of the current month to everyone who can open the project, and the resource statistics still show the number of its unpaid bills.
- **Upload links for sandbox templates** are signed with a key that no link contains. Links that an earlier version made no longer work: ask for a new one.
- A person can have at most 50 valid API tokens, and a person or service account at most 50 valid project tokens in a project. Existing tokens keep working; above the limit, revoke one before you make another.
- An organization, card, payment or billing profile that you cannot open gives the same answer as one that does not exist.
- When the old S3 key cannot be removed after a rotation, the warning says what to do and no longer includes the storage system's answer. Sign-in setup, project sync and template updates also keep internal errors in the server log.
- Saved cards no longer include the payment provider's reference in the API. New registry tokens and sandbox API keys are not kept by browser or proxy caches.
- A project quota with an unknown or misspelt key is refused instead of saved. The list of instance metadata options refuses a provider that is not attached to the project.
