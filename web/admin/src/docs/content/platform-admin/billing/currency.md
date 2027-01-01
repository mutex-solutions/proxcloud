# Platform Currency

ProxCloud runs on a single currency. Whatever you choose is used everywhere money shows up: price plan amounts, customer bills and invoices, account credits, deposits, and suspension thresholds.

## Choosing the base currency

Open **System → Billing configuration**, remain on the **Business details** tab, and pick the **Base currency** from the list (ISO codes with their names, such as `EUR — Euro`). The configuration won't save until a base currency is set.

![Current Base currency selector open over synthetic billing configuration](/docs-img/billing-configuration-base-currency.png)

*Current UI, synthetic local mock configuration; no currency change was saved.*

## Decide once, before launch

Choose the currency before you set prices or onboard customers. You can change it freely until the first customer is active or the first bill, payment, credit, savings contract or order exists. Prices are not converted: a price of 10 stays 10, read in the new currency. Customers who have signed up but are not active yet move to the new currency.

From then on the base currency is fixed, because nothing converts the stored amounts and a card is not collected across currencies. A save or a deletion that would change or remove it is refused with a message that names the currency in use, and nothing is stored. Every other billing setting can still be changed.

With several billing configurations, the currency in effect is the one of the first configuration by ID, which need not be the default one this page shows. Registry and Managed Vault price forms and the setup rate-card preview use the currency in effect.

If an older release stored a nonempty code that is no longer accepted, such as `usd`, keep that exact code to save other settings. Changing it, even to `USD`, still counts as a currency change.

Check that your payment gateway accepts charges in the currency you choose. Invoices use the [built-in PDF generator](/docs/platform-admin/billing/invoicing), not an invoicing gateway.
