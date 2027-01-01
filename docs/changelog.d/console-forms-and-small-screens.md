### Fixed

- Back could hide a newly issued operator API key before its secret appeared. The console now keeps the page open until you confirm that you saved the key.
- Rapid clicks no longer submit the same price plan, pricing rule or S3 access key twice while a request is pending. If a plan or rule reply is lost, the console refreshes the list and warns you to check it before retrying. Duplicate rules can charge twice.
- On phones, Docs and Console links keep their screen reader names, wide tables accept keyboard focus and the S3 command wraps. Template tabs scroll within the page, and physical server settings fit the screen. On tablets, server actions wrap instead of squeezing the name into a single column of letters.
