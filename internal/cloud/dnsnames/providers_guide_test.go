package dnsnames

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

var updateGuide = flag.Bool("update", false, "rewrite docs/dns-providers.md from the DNS provider table")

func TestDNSProviderGuide(t *testing.T) {
	const path = "../../../docs/dns-providers.md"
	const command = "go test ./internal/cloud/dnsnames -run TestDNSProviderGuide -update"
	var b strings.Builder
	fmt.Fprintf(&b, `# DNS providers

<!-- Generated from the DNS provider table. Run %s -->

If the portal offers a CNAME, add that record once. You do not need to give the portal a key.
Otherwise, use the smallest permissions your DNS provider offers. Enter credentials in the portal or through the [API](api.md#dns-tokens-of-a-project), never in chat.

Saving a credential only checks which domains it sees. To prove writing for a name, run a check with that name.
The portal adds a random TXT value at the challenge name and removes it. That proves writing there, not across the domain.
`, command)
	for _, p := range Providers {
		if p.Guide != "#"+p.ID || p.Reach == "" || p.Zones != "named" && p.Zones != "list" {
			t.Fatalf("incomplete guide for %s", p.ID)
		}
		fmt.Fprintf(&b, "\n<a id=%q></a>\n\n## %s (`%s`)\n\n%s\n\n", p.ID, p.Name, p.ID, p.Reach)
		if p.Proof == "fake" {
			b.WriteString("Tested against a fake API only. Tell us how it went.\n\n")
		} else {
			date, live := strings.CutPrefix(p.Proof, "live ")
			if _, err := time.Parse(time.DateOnly, date); !live || err != nil {
				t.Fatalf("%s: proof must be fake or live with a date", p.ID)
			}
			fmt.Fprintf(&b, "Proven live, %s.\n\n", date)
		}
		if p.records() {
			b.WriteString("- Certificates and connected zones. Connecting a zone lets you edit its records in the portal.\n")
		} else {
			b.WriteString("- Certificates only. The portal adds and removes TXT values at challenge names.\n")
		}
		if p.Zones == "named" {
			b.WriteString("- The portal reads the one zone you specify.\n")
		} else {
			b.WriteString("- The portal lists all domains the credential can see.\n")
		}
		switch p.Writes {
		case "values":
			b.WriteString("- Each TXT value is a separate record. Other values stay in place.\n")
		case "guarded-set":
			b.WriteString("- The provider rejects a change if someone else edited the TXT set first.\n")
		case "set":
			b.WriteString("- Avoid editing the same TXT set during a check or renewal. A change made at the same time can be lost.\n")
		}
		for _, f := range p.Fields {
			rules := []string{f.Kind}
			if f.Optional {
				rules = append(rules, "optional")
			} else {
				rules = append(rules, "required")
			}
			if f.Secret {
				rules = append(rules, "secret")
			}
			if len(f.Choices) > 0 {
				rules = append(rules, strings.Join(f.Choices, " or "))
			}
			if f.Max > 0 {
				rules = append(rules, fmt.Sprintf("up to %d bytes", f.Max))
			}
			if f.Pattern != "" {
				rules = append(rules, "pattern `"+f.Pattern+"`")
			}
			fmt.Fprintf(&b, "- **%s** (`%s`, %s): %s.\n", f.Label, f.Name, strings.Join(rules, ", "), strings.TrimSuffix(f.Help, "."))
		}
		if p.ID == "desec" {
			b.WriteString(`
In deSEC, create a dedicated API token with domain creation, domain deletion,
and token management turned off. Leave automatic policy creation off. Use the
shield icon next to the token to manage its [write policies](https://desec.readthedocs.io/en/latest/auth/tokens.html#token-scoping-policies).

1. Add the default deny policy first:

   ` + "```json" + `
   {"domain": null, "subname": null, "type": null, "perm_write": false}
   ` + "```" + `

2. Allow TXT writes at the exact challenge name. For a certificate for
   ` + "`example.org`" + ` or ` + "`*.example.org`" + `, use:

   ` + "```json" + `
   {"domain": "example.org", "subname": "_acme-challenge", "type": "TXT", "perm_write": true}
   ` + "```" + `

   Replace the domain with your deSEC zone. For ` + "`shop.example.org`" + ` in this zone,
   use ` + "`_acme-challenge.shop`" + `. Add an exact rule for every other challenge name
   the project needs. A wildcard in the subname does not expand.
3. Add the token in the certificate form to check the certificate name. If the
   token is already saved, use the [check API](api.md#dns-tokens-of-a-project)
   with the certificate name. **Prove writing** on the saved-token page checks
   only the zone apex. Listing a domain does not prove write access.

New TXT sets use the domain's minimum TTL. Existing sets keep their TTL.
`)
		}
	}
	if *updateGuide {
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != b.String() {
		t.Fatalf("DNS provider guide missing or stale; run %s", command)
	}
}
