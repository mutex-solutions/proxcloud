### Upgrade notes

- **Upload URLs of template build contexts that were handed out before the upgrade stop working.** Start the template
  build again; the SDK asks for a new URL by itself.

### Fixed

- **A read-only personal access token only reads.** The two routes that confirm a payment or a card on return from the
  payment page are `GET` but write; they now refuse such a token with `401`. The console is not affected.
- **An upload URL for a template build context has an end.** It was valid for every context of the template until the
  template was deleted. It is now good for one context, and the upload has to start within an hour. An upload that has
  started may take longer.
- **Signed requests have a body cap on every route.** The upload routes without a cap also had none for a request with
  an AWS SigV4 signature, whose body is read into memory to check it. Such a request is now held to
  `PROXCLOUD_SERVER_MAX_BODY_BYTES`, or to 16 MiB when that is `0`.
- **A new cluster or database never takes an id that is in use.** Ids are random. In the rare case that one repeats,
  the create now fails before it writes anything, and a new try gets another id. Before, it replaced the deployment
  record of the other cluster or database.
- **One message for a URL whose host is not public.** Image and ISO imports and the import of an identity provider's
  metadata answered differently for a name that does not exist and for one with an internal address. Both now say
  that the host does not resolve to a public address.
