// Package org implements the Organization slice: org CRUD + members + RBAC.
package org

import "time"

// Organization is a document in the `organization` collection.
type Organization struct {
	ID               string         `json:"id,omitempty"`
	Name             string         `json:"name"`
	Description      string         `json:"description,omitempty"`
	BillingProfileID string         `json:"billingProfileId,omitempty"`
	CustomInfo       map[string]any `json:"customInfo"`
	CreatedAt        *time.Time     `json:"createdAt,omitempty"`
	UpdatedAt        *time.Time     `json:"updatedAt,omitempty"`
}

// Member is a document in the `organization_members` collection. Role is roles[0].
type Member struct {
	ID             string     `json:"id,omitempty"`
	OrganizationID string     `json:"organizationId"`
	Sub            string     `json:"sub"`
	Roles          []string   `json:"roles"`
	Joined         *Joined    `json:"joined,omitempty"` // set when the member came in by accepting an invitation
	CreatedAt      *time.Time `json:"createdAt,omitempty"`
	UpdatedAt      *time.Time `json:"updatedAt,omitempty"`
}

// Joined records an accepted invitation on the membership it made: the kind, how the person who
// accepted it (the member's sub) signed in (user.SignInMethod), and who sent it. The inviter reads
// it in the member list.
type Joined struct {
	Invitation string    `json:"invitation"` // "organization" or "project"
	Method     string    `json:"method"`
	InvitedBy  string    `json:"invitedBy,omitempty"`
	At         time.Time `json:"at"`
}

// Role returns roles[0] (the member's effective role), or "" if none.
func (m *Member) Role() string {
	if len(m.Roles) > 0 {
		return m.Roles[0]
	}
	return ""
}
