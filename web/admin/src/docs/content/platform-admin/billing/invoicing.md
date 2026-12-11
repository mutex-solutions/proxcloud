# Invoicing

Across a billing cycle ProxCloud accrues usage onto a running bill, then converts that bill into an invoice when the cycle closes. It produces every invoice itself, as a PDF.

## The built-in PDF generator

The built-in generator draws every invoice and needs no outside service. It builds each invoice from your business details, the bill's line items, and any [tax rates](/docs/platform-admin/billing/tax) that apply. Customers download their invoices from the client portal; admins can pull them from **Client area → Customer bills**.

## The seller block

The seller details printed on every invoice come from **System → Billing configuration → Business details**:

| Field | Used for |
|---|---|
| Business name | The seller name on the document. |
| VAT id | Stored and not printed. |
| UEN | Printed under the address, and in the page footer beside the business name. |
| GST registration no. | Printed only while **GST registered** is on. |
| GST registered | On: an issued bill is titled **TAX INVOICE** and prints its tax lines and the total with tax. Off: it is titled **INVOICE**, prints no tax line, and its total is the net. |
| Country / City / Address / Postal code | The seller address block. |
| Base currency | The currency of all amounts (see [Currency](/docs/platform-admin/billing/currency)). |

Fill these in before your first cycle closes — invoices that have already been issued are not regenerated.

## The Invoice gateway and Mail gateway selections

**System → Billing configuration → Business details** has an **Invoice gateway** and a **Mail gateway** dropdown. Both selections are stored and not used: invoices are always the built-in PDF, and billing emails go out the same way as every other email.

## The billing cycle

Bills run on a monthly cycle: usage accrues through the month and the invoice is cut when the cycle closes. The per-tick rating granularity — the minute/hour/month divisors — is set under **Billing configuration → Settings → Time unit limits**; see [Price Plans](/docs/platform-admin/billing/price-plans).
