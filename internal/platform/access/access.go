// Package access stores organization groups and grants. Permission decisions belong to rbac.
package access

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
)

type Principal struct {
	Type string `json:"type"` // user or group
	ID   string `json:"id"`   // user sub or group id
}

type Grant struct {
	ID             string     `json:"id"`
	OrganizationID string     `json:"organizationId"`
	ProjectID      string     `json:"projectId,omitempty"`
	ResourceID     string     `json:"resourceId,omitempty"`
	Principal      Principal  `json:"principal"`
	MembershipID   string     `json:"membershipId,omitempty"` // user grants only
	Level          string     `json:"level"`
	ExpiresAt      *time.Time `json:"expiresAt,omitempty"`
	MadeBy         string     `json:"madeBy"`
	CreatedAt      time.Time  `json:"createdAt"`
}

// GrantID makes a second grant to the same principal at the same place a replacement.
func GrantID(orgID, projectID, resourceID, principalType, principalID string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{orgID, projectID, resourceID, principalType, principalID}, "\x00")))
	return "gr_" + hex.EncodeToString(sum[:12])
}

type Group struct {
	ID             string    `json:"id"`
	OrganizationID string    `json:"organizationId"`
	Name           string    `json:"name"`
	IDPGroup       string    `json:"idpGroup,omitempty"`
	IDPAlias       string    `json:"idpAlias,omitempty"`
	MadeBy         string    `json:"madeBy"`
	CreatedAt      time.Time `json:"createdAt"`
}

type GroupMember struct {
	ID             string     `json:"id"` // groupId/membershipId
	OrganizationID string     `json:"organizationId"`
	GroupID        string     `json:"groupId"`
	Sub            string     `json:"sub"`
	MembershipID   string     `json:"membershipId"`
	SignedInAt     *time.Time `json:"signedInAt,omitempty"` // provider groups only
	AddedBy        string     `json:"addedBy"`
	CreatedAt      time.Time  `json:"createdAt"`
}

type Query struct{ OrganizationID, MembershipID, ProjectID, ResourceID string }
type Membership struct{ OrganizationID, ID string }

type Places struct {
	OrganizationIDs []string
	Projects        []ProjectPlace
	Servers         []ServerPlace
}

// A reader must compare the organization with the project's current one, even for
// somebody who belongs to both sides of a move.
type ProjectPlace struct{ OrganizationID, ProjectID string }
type ServerPlace struct {
	OrganizationID string
	rbac.Grant
}
