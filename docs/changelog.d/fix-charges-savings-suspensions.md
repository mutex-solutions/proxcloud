### Fixed

- **The last month of a savings contract is discounted to its end.** A contract became `EXPIRED` at midnight, before the last
  passes of its last month had charged, and the discount stood still from then on. A prepaid contract below its commitment
  was charged again for that last usage, normally a minute or an hour and more when passes ran late. A contract without
  upfront payment lost the discount of the whole month when its usage reached the commitment only in those passes. Bills
  already issued are not changed. You can correct one by hand, but exactly only if you know two things for certain: the
  contract's commitment, rate and covered resources as they were in that month, and the covered usage before it was
  rounded. The amounts on an issued bill are rounded to cents, and 99.996 that is printed as 100.00 does not reach a
  commitment of 100.
  - The discount that was due: for a prepaid contract, the smaller of the commitment and the covered usage. Without upfront
    payment, the commitment times the discount rate if the usage reached the commitment, otherwise nothing.
  - Subtract the contract's discount that is on the bill. The correction is at most the net total of the bill after all its
    discounts, because a bill does not go below zero.
  - This is an amount before tax. Account credit is given without tax: the tax is added when the credit pays a bill. A
    refund in money includes the tax of the original bill. Give one of the two, not both.
  - If the contract was edited since, or if the usage is so close to the commitment that rounding can decide, do not
    calculate it from the bill. Compare it with your own records first.
- **A rented server that a port fault has cut off is no longer charged after the fault.** With more than 100 such rentals at
  a site some were never reached and stayed on the bill. A return that came before the next check, which runs every
  minute, was charged up to the return. A month that began between the fault and the check was charged in full where the
  price is monthly. The charge now ends together with the port, also at a portal whose rental configuration was taken away,
  and a monthly charge waits for a fault that is being recorded. A rental that an older version cut off and left on the bill
  is taken off it before the next charge, with or without the rental configuration. Bills already issued are not changed.
- **A payment ends a suspension made through the Admin API before v0.20.0 while a warning was open.** The payment closed
  the warning and recorded the end of the suspension, but the customer stayed suspended until an operator clicked
  **Resume**.
- **Suspend and resume change the profile and its warning together.** When the second write failed, a payment could no
  longer end the suspension. A review that runs at the same moment no longer closes the suspension an operator just made,
  and a warning that is opened at the same moment no longer lets a payment end it.
- **A payment that arrives while the regular check suspends the customer is no longer lost.** The bill was paid, but the
  customer stayed suspended until an operator clicked **Resume**.
- **Savings shows the bank transfer for an upfront contract:** reference, amount and bank details. It only said that they
  were sent by email, also on a site without a mail server. The bank transfer panel no longer says so either. A transfer
  registered from now on names its contract (`savingsContractId` and `savingsPlanName` in the API), so a deposit of the same
  amount is not taken for it. Older ones are listed under **Funds**.
- **A bank transfer is saved together with its deposit.** When the second write failed, the transfer was listed without its
  savings contract, and its approval gave account credit instead of starting the contract.
- **A waiting bank transfer shows the details of the bank it was registered with.** With more than one bank gateway, it
  showed those of the first.
- **The refund of a captured Airwallex card check is asked for again when it fails.** The second request used the reference
  of the first, which Airwallex answers with the refund that failed.
