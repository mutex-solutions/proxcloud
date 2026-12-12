### Upgrade notes

- **Admin API: a SigV4 request whose scope date is not the day of `X-Amz-Date`, or whose signed headers leave out `host`
  or `x-amz-date`, is refused** (#902, refs #889, `pkg/auth/sigv4.go`). It gets `401` with an empty body, the answer of
  any other signature that does not verify. A signer that follows the AWS SigV4 spec is not affected: `curl
  --aws-sigv4`, the installer's and the seed script's signers and the MCP server's own calls already sign
  `host;x-amz-date` with the scope date of `X-Amz-Date`. A signer of your own that does otherwise has to sign both
  headers and take the scope date from the first eight characters of `X-Amz-Date`.

### Security

- **Admin API: the SigV4 check enforces the rules of its authentication page** (#902, refs #889, `pkg/auth/sigv4.go`,
  `docs/auth.md`, `web/admin/src/docs/content/reference/authentication.md`). The date of the credential scope has to be
  the day of `X-Amz-Date`, and `SignedHeaders` has to include `host` and `x-amz-date`. Before, a request signed with the
  right secret was accepted with a scope date of another day, or with a signature that did not cover the host it was
  sent to. The secret was needed either way. The clock-skew window, the region and service of the scope and the rest of
  the check are unchanged. Checked by `TestVerifySigV4ScopeDateAndSignedHeaders` (`pkg/auth/sigv4_test.go`, CI job
  `go-test`). Not verified on a lab.
