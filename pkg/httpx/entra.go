package httpx

import (
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// EntraPersonalTenant is the tenant of Microsoft's personal accounts. It is no organization's.
const EntraPersonalTenant = "9188040d-6c67-4c5b-b112-36a304b66dad"

// EntraClaims is what Microsoft Entra said about a person at their last sign-in through an organization's provider with
// guest access. The ids are GUIDs in lower case, "" when the claim held anything else.
type EntraClaims struct {
	Tenant     string `json:"tenant"`     // the tenant they signed in to
	Object     string `json:"object"`     // their object in that tenant
	Home       string `json:"home"`       // the tenant their account lives in, "" when the idp claim names no Entra tenant
	Email      string `json:"email"`      // the email claim of the ID token, as sent
	EmailOwner bool   `json:"emailOwner"` // xms_edov: the domain of Email belongs to the home tenant
}

// NewEntraClaims reads the claims; nil when the token names neither a tenant nor an object.
func NewEntraClaims(tid, oid, idp, email string, edov any) *EntraClaims {
	if tid == "" && oid == "" {
		return nil
	}
	return &EntraClaims{Tenant: EntraGUID(tid), Object: EntraGUID(oid), Home: entraHome(idp), Email: email,
		EmailOwner: edov == true || edov == "true" || edov == "1"}
}

// EntraGUID returns s in lower case when it is a GUID in Entra's form (8-4-4-4-12), else "".
func EntraGUID(s string) string {
	if len(s) != 36 || uuid.Validate(s) != nil { // the package knows three more forms, of other lengths
		return ""
	}
	return strings.ToLower(s)
}

var entraIdP = regexp.MustCompile(`^https://(?:sts\.windows\.net/([^/]+)|login\.microsoftonline\.com/([^/]+)/v2\.0)/?$`)

func entraHome(idp string) string {
	m := entraIdP.FindStringSubmatch(idp)
	if m == nil {
		return ""
	}
	home := EntraGUID(m[1] + m[2])
	if home == EntraPersonalTenant {
		return ""
	}
	return home
}
