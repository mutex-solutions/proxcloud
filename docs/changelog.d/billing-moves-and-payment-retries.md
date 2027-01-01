### Fixed

- Projects with sandboxes, builds, sandbox snapshots or functions can no longer move to a billing profile that cannot pay for them, even during creation.
- If an operator suspends a customer during a billing warning, the customer no longer gets a second suspension notice.
- If an operator suspends a customer again during a review, a VM resume or the resume email, the projects and VMs stay suspended. A later payment that clears the debt can still end the suspension.
- A suspension no longer deletes the sandboxes of a project that another customer pays for by the time the suspension reaches it.
- A project can no longer end up running in an organization that loses its billing profile during the move.
- If two operators change the billing profile of an organization at the same time, each customer is charged for its own part of the time.
- A change of an organization's name or description no longer undoes a change of its billing profile made at the same time.
- If an operator disables a project while its VMs are being resumed, all of its VMs end up paused. If Proxmox VE does not answer at that moment, a later pass of the suspension job pauses them.
- A VM no longer keeps running under a suspended customer, or stays paused after the customer paid, when the portal lost contact with Proxmox VE during the change before.
- The payment scanner no longer logs an error every 20 minutes when the credit from a deposit has already been spent on another bill.
