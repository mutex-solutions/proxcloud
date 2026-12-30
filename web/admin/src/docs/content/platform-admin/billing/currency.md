# Platform Currency

ProxCloud runs on a single currency. Whatever you choose is used everywhere money shows up: price plan amounts, customer bills and invoices, account credits, deposits, and suspension thresholds.

## Choosing the base currency

Open **System → Billing configuration**, remain on the **Business details** tab, and pick the **Base currency** from the list (ISO codes with their names, such as `EUR — Euro`). The configuration won't save until a base currency is set.

![Current Base currency selector open over synthetic billing configuration](/docs-img/billing-configuration-base-currency.png)

*Current UI, synthetic local mock configuration; no currency change was saved.*

## Decide once, before launch

Choose the currency before you set prices or onboard customers. Changing the base currency does not convert amounts on price plans, bills or credits. Existing billing profiles keep their currency. If it differs from the new base currency, card collection fails before the card is charged: the collector has no exchange-rate source.

Check that your payment gateway accepts charges in the currency you choose. Invoices use the [built-in PDF generator](/docs/platform-admin/billing/invoicing), not an invoicing gateway.
