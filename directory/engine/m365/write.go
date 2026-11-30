package m365

import "context"

// Sku is one subscribed license with its counts (Graph subscribedSku).
type Sku struct {
	ID         string `json:"skuId"`
	PartNumber string `json:"skuPartNumber"` // for example SPE_E3
	Enabled    int    `json:"enabled"`       // prepaidUnits.enabled
	Consumed   int    `json:"consumed"`      // consumedUnits
	Plans      []Plan `json:"plans,omitempty"`
}

// Available is the number of unassigned licenses.
func (s Sku) Available() int { return s.Enabled - s.Consumed }

// Plan is one service plan inside a SKU.
type Plan struct {
	ID   string `json:"servicePlanId"`
	Name string `json:"servicePlanName"`
}

// LicenseAssignment adds one SKU with optional disabled plans (Graph
// assignedLicense).
type LicenseAssignment struct {
	SkuID         string   `json:"skuId"`
	DisabledPlans []string `json:"disabledPlans,omitempty"`
}

// Writer is a Tenant that can also make the onboarding changes (D4). Every
// call runs as the signed-in technician through delegated permissions, so
// Entra applies that person's roles (design 6.2a, Q22).
type Writer interface {
	Tenant
	// SubscribedSkus lists the tenant's licenses with counts and plans.
	SubscribedSkus(ctx context.Context) ([]Sku, error)
	// AssignLicenses adds and removes licenses on a user (Graph assignLicense).
	AssignLicenses(ctx context.Context, userID string, add []LicenseAssignment, removeSkuIDs []string) error
	// SetUsageLocation sets a user's usageLocation (two-letter country code),
	// required before a license can be assigned.
	SetUsageLocation(ctx context.Context, userID, location string) error
	// GroupByID reads one group; nil when it does not exist.
	GroupByID(ctx context.Context, id string) (*Group, error)
	// FindGroups finds cloud groups whose display name starts with text, for
	// pickers and for templates that name groups.
	FindGroups(ctx context.Context, text string) ([]Group, error)
	// AddGroupMember adds a user to a cloud group; already a member is not an
	// error.
	AddGroupMember(ctx context.Context, groupID, userID string) error
	// RemoveGroupMember removes a user from a cloud group; not a member is
	// not an error.
	RemoveGroupMember(ctx context.Context, groupID, userID string) error
}
