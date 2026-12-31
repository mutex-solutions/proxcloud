## 2026-12-31: Unfinished charges are cancelled at the gateway

**What changed:** The payment gateway boundary has `CancelPaymentIntent` (Stripe and Airwallex). The transaction scanner cancels
a charge that the gateway says did not succeed, declined or never confirmed, and then sets it `FAILED`
(`CollectService.endUnfinishedCharge`). `ReconcileVolumeRows` waits up to a minute for the cluster list to show a VM's name.
`sourceInPool` reads every network of an isolation rule. The suspension job writes single fields of a suspension process.

**Why:** A process that stopped between the stored payment id and the confirm left a charge that nobody would finish, and it
blocked its bill until an operator closed it. The payment is cancelled first, so it can never charge the card beside the next one.

**Diagrams updated:** none; the containers and their relations are the same.
