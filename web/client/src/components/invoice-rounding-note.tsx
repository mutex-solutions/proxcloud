import { Link } from "react-router-dom"

export function InvoiceRoundingNote() {
  return (
    <p className="mt-1 text-xs text-muted-foreground">
      When your invoice is issued, each item is{" "}
      <Link
        to="/docs/concepts/billing-and-metering/invoice-rounding"
        className="text-primary-text underline underline-offset-4"
        onClick={(event) => {
          // Billing history rows also navigate when clicked.
          event.stopPropagation()
        }}
      >
        rounded to the nearest cent
      </Link>
      , so the total can differ from your running total.
    </p>
  )
}
