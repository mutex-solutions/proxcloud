### Fixed

- **A volume that a restore brings back is listed at once.** When a backup held a volume that was deleted since, the volume
  came back with the server, but it was missing in the portal until the next services sync. The restore now waits up to a
  minute for Proxmox to list the server under its name, and then adds the volume with the date of the backup.
- **A bill is no longer blocked by a card payment that was never finished.** When the portal stopped just before it confirmed a
  charge, or lost the answer to a declined one, the charge stayed pending and the bill could not be paid. The payment check
  (every 20 minutes) now cancels such a payment at Stripe or Airwallex and then marks it failed, so that the customer can pay
  again. A charge that may still take money is left as it is. For a charge older than 24 hours use **Re-check** on the billing
  profile in the operator console.
- **Networks of one project keep reaching each other after a change of `cidrPool`.** A project with networks inside and outside
  the pool could lose the traffic between its networks when the portal wrote its firewall rules again. On a site where that has
  happened already, delete the project's `proxcloud:isolation:<project id>` rules under Datacenter > Firewall and run a
  provider sync: it puts them back in the right place.
- **A suspension by an operator is not lost to the billing job.** When an operator suspended a customer while the job was sending
  its warning, the job overwrote the operator's mark, and a later pass could end the suspension by itself.
