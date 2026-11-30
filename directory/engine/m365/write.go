package m365

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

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

// ErrNoUsageLocation reports that Microsoft 365 refused a license because the
// user has no usage location; SetUsageLocation first.
var ErrNoUsageLocation = errors.New("the user has no usage location, which Microsoft 365 needs before it assigns a license")

// ErrNoLicensesAvailable reports that a SKU has no unassigned licenses left.
var ErrNoLicensesAvailable = errors.New("no unassigned licenses of this kind are left")

// LicenseError is a license assignment Microsoft 365 refused for a reason
// the onboarding job can name. Its message is Graph's own (or, in the fake,
// a message shaped like Graph's); errors.Is matches Reason, and the
// underlying GraphError keeps ErrForbidden and ErrNotSignedIn working.
type LicenseError struct {
	Reason error // ErrNoUsageLocation or ErrNoLicensesAvailable
	Err    *GraphError
}

func (e *LicenseError) Error() string   { return e.Err.Error() }
func (e *LicenseError) Unwrap() []error { return []error{e.Reason, e.Err} }

// licenseError recognises the assignLicense refusals the job can explain and
// returns every other error unchanged. Graph answers both with 400; the
// matching is on Graph's message, which is not a documented contract, so an
// unrecognised message still reaches the technician as Graph wrote it.
func licenseError(err error) error {
	var ge *GraphError
	if !errors.As(err, &ge) || ge.Status != http.StatusBadRequest {
		return err
	}
	s := strings.ToLower(ge.Code + " " + ge.Message)
	var reason error
	switch {
	case strings.Contains(s, "usage location") || strings.Contains(s, "usagelocation"):
		reason = ErrNoUsageLocation
	case strings.Contains(s, "enough licenses") || strings.Contains(s, "available licenses") ||
		strings.Contains(s, "no licenses available") || strings.Contains(s, "countviolation") ||
		strings.Contains(s, "insufficient licen"):
		reason = ErrNoLicensesAvailable
	default:
		return err
	}
	return &LicenseError{Reason: reason, Err: ge}
}

// validGUID reports whether id has the 8-4-4-4-12 hexadecimal shape of an
// Entra object, SKU or service plan ID.
func validGUID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// usageLocation checks a two-letter country code (ISO 3166-1 alpha-2, as
// Graph's usageLocation) and returns it in upper case.
func usageLocation(loc string) (string, error) {
	loc = strings.TrimSpace(loc)
	if len(loc) != 2 || !isASCIILetter(loc[0]) || !isASCIILetter(loc[1]) {
		return "", fmt.Errorf("m365: %q is not a two-letter country code for the usage location", sanitize(loc, 40))
	}
	return strings.ToUpper(loc), nil
}

func isASCIILetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }
