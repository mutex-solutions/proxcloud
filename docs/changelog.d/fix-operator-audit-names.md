### Fixed

- **The operator's audit log now names what was changed, and with which values.**
  - Creating, changing or deleting an organization's custom role is an event of that role, with its name and permissions.
    It was filed under the organization, and a deletion did not say which role was gone.
  - Changing a payment transaction records the old and the new values. Deleting a transaction, an account credit, a
    promotional credit, a bill or a savings contract records what it held, with the amount.
  - Cancelling a project's scheduled deletion is `CANCEL_DELETION`, no longer another deletion.
  - A billing profile made for an organization, a price plan's rule and the decision on a billing profile's validation have
    a resource type of their own.
- **Running a job by hand is in the operator's audit log.** A call to `/api/v1/admin/job/*` writes a `RUN` event with who
  ran which job, also when the job ended with an error. Until now it left no entry.
- **Checks no longer appear as changes.** The health check of a payment gateway, the metrics test and the release check of
  a provider and the preview of a PDF template wrote a `CREATE` event although they create nothing. Deleting a bill or a
  promotional credit that does not exist, and scheduling a deletion that is scheduled already, write no event either.
