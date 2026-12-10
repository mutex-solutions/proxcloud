### Security

- **Sandbox templates: the mcp-gateway image ships unzipper 0.12.5** (#829, #830, refs #820, #821,
  `deploy/templates/mcp-gateway/package.json`, `package-lock.json`, `Dockerfile`). desktop-commander 0.3.1 pulled
  exceljs 4.4.0 and with it unzipper 0.10.14 (CVE-2026-59972, Zip Slip, fixed in 0.12.4); no released
  desktop-commander or exceljs accepts a fixed unzipper, so an override lifts it, past the range exceljs declares,
  until exceljs supports `^0.12.4`. The image build fails unless every installed unzipper is 0.12.5. Checked by
  building the image: every catalog server starts and lists its tools, and exceljs writes and reads a workbook, also
  through its streaming reader. Not verified on a lab.
