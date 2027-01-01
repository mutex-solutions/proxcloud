package httpx

// Guest binds an account to the organization and identity proven at first sign-in.
type Guest struct {
	OrganizationID string `json:"organizationId"`
	TenantID       string `json:"tenantId"`
	ObjectID       string `json:"objectId"`
	HomeTenantID   string `json:"homeTenantId"`
	Email          string `json:"email"` // user.NormalEmail form
}
