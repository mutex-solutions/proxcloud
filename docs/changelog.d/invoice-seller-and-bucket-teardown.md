### Fixed

- Invoices and receipts no longer lose the seller's name and tax number because of one field of the billing
  configuration. A zip code or UEN that an API client had stored as a number made the whole seller unreadable: invoices
  went out without it, and the finance mailbox got no emails. Stored numbers are now read as text, so an invoice
  downloaded again shows the seller. New values of the wrong type are refused with `400`. If the seller still cannot be
  read, a download fails and a bill email goes out without its PDF. An operator's download also fails, instead of
  leaving the customer out, when the billing profile cannot be read. The operator console does not turn such a seller
  value into text or drop it when something else is saved: the save is refused until the field is corrected.
- Deleting a project no longer reports success while its buckets stay on a RustFS store. This could happen when the
  provider's `uidPrefix` had changed and the project's stored S3 credential could not be read. The project now stays in
  deletion and is tried again.
- After a change of a provider's `uidPrefix`, the sync still finds the buckets of existing projects. Before, on RustFS,
  they disappeared from the console and from the bill.
