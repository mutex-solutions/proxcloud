### Upgrade notes

- **Every SAML provider of an organization checks signatures.** Within minutes of the upgrade the API turns the check on
  for each one that has it off. Such a provider can have a certificate: earlier Keycloak versions, also the 26.6.2 that
  the Helm chart ran before v0.16.1, left the check off when the metadata did not mark the certificate for signing. To
  find them before the upgrade, open the SAML providers named `org-...` of the customer realm in Keycloak and look for
  `Validate Signatures` off. Afterwards the API log names each one with its organization and alias:
  `did not check signatures; the check is turned on`.
  - A provider keeps working when its identity provider signs with a certificate Keycloak holds for it. When it does not
    sign, or signs with another key, Keycloak refuses its sign-ins
    (`Invalid signature in response from identity provider`). The organization turns signing on, publishes the
    certificate in its metadata and saves the provider again, which reads the metadata again.
  - A provider without a signing certificate is refused every sign-in, and the API log also says
    `an organization's SAML provider has no signing certificate` every five minutes. A certificate for encryption only
    counts as none. The organization publishes the certificate in its metadata and saves the provider again, or removes
    the provider and adds it again, which also ends the sessions made through it.
  - Where single sign-on is enforced, a break-glass owner does this.
  - Sign-ins through a provider that had the check off were not checked for who signed them, and their accounts and
    sessions stay. Review the members of those organizations.

### Security

- **SAML sign-ins are always checked for a signature.** Metadata without a signing certificate (none, or one for
  encryption only) answers `400` when it is saved, and **Test** says what is missing. Every SAML provider of
  an organization has `Validate Signatures` on in Keycloak, and the API turns it on again when it is off. OIDC
  providers check the signature of the ID token, as before.
- **Every address in SAML metadata that Keycloak calls is checked when a provider is saved**, the artifact resolution service
  too: `https`, and no internal address.
