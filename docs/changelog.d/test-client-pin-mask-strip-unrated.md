### Fixed

- **Three guards of the customer console's pages have tests** (#619, `web/client/e2e`; no product code). Each could be
  removed with every suite still passing. `server-create-preview.spec.ts`: Create server's request preview and its
  Copy button show the password as `••••••••` and never the one typed; a flavor that the price preview rates at
  zero shows no price, not `$0.00 /mo`. `billing.spec.ts`: the summary strip of a prepaid profile shows the balance,
  the month so far, the month-end estimate and the days of credit left at today's rate (`floor(balance / rate)`,
  on a fixed day), and a postpaid profile shows `—` and "Bills are charged to your card" in place of the days. The
  mock API takes three hooks for them: `__mockBillingSummary`, `__mockCostInfo` and `__mockPrices`. Each spec fails
  with its guard taken out (the preview built with the typed password, the postpaid line of `creditLeft` removed,
  the forecast rate of `dailyBurn` removed, `monthlyPrice` taking zero as a price).
