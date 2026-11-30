package m365

import (
	"context"
	"net/http"
	"strings"
	"sync"
)

// FakeTenant is an in-memory Tenant for tests and demo mode.
type FakeTenant struct {
	mu      sync.Mutex
	Org     Organization
	Users   []User
	Groups  map[string][]Group  // user ID to groups
	Devices map[string][]Device // user ID to devices
	Methods map[string][]string // user ID to method kinds
	// Skus are the tenant's subscriptions (Writer): AssignLicenses consumes a
	// unit and removing a license frees one.
	Skus []Sku
	// CloudGroups is the group catalogue that GroupByID and FindGroups search
	// and AddGroupMember adds from; membership is kept in Groups.
	CloudGroups []Group
	// Forbid makes the named calls ("UserDevices", "AssignLicenses", ...)
	// return ErrForbidden, to try a technician without the role.
	Forbid map[string]bool
	Who    string
}

// NewFakeTenant returns an empty tenant.
func NewFakeTenant(who string) *FakeTenant {
	return &FakeTenant{Who: who, Groups: map[string][]Group{}, Devices: map[string][]Device{}, Methods: map[string][]string{}, Forbid: map[string]bool{}}
}

func (f *FakeTenant) check(ctx context.Context, call string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.Forbid[call] {
		return ErrForbidden
	}
	return nil
}

func (f *FakeTenant) Account() string { return f.Who }

func (f *FakeTenant) Organization(ctx context.Context) (Organization, error) {
	if err := f.check(ctx, "Organization"); err != nil {
		return Organization{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Org, nil
}

func (f *FakeTenant) find(ctx context.Context, call string, match func(User) bool) (*User, error) {
	if err := f.check(ctx, call); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.Users {
		if match(u) {
			c := u
			return &c, nil
		}
	}
	return nil, nil
}

func (f *FakeTenant) UserByImmutableID(ctx context.Context, id string) (*User, error) {
	return f.find(ctx, "UserByImmutableID", func(u User) bool { return id != "" && u.OnPremisesImmutableID == id })
}

func (f *FakeTenant) UserBySID(ctx context.Context, sid string) (*User, error) {
	return f.find(ctx, "UserBySID", func(u User) bool { return sid != "" && strings.EqualFold(u.OnPremisesSecurityIdentifier, sid) })
}

func (f *FakeTenant) UsersByName(ctx context.Context, v string) ([]User, error) {
	if err := f.check(ctx, "UsersByName"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []User
	for _, u := range f.Users {
		if v != "" && (strings.EqualFold(u.UserPrincipalName, v) || strings.EqualFold(u.Mail, v)) {
			out = append(out, u)
		}
	}
	return out, nil
}

func (f *FakeTenant) UserGroups(ctx context.Context, id string) ([]Group, error) {
	if err := f.check(ctx, "UserGroups"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Group(nil), f.Groups[id]...), nil
}

func (f *FakeTenant) UserDevices(ctx context.Context, id string) ([]Device, error) {
	if err := f.check(ctx, "UserDevices"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Device(nil), f.Devices[id]...), nil
}

func (f *FakeTenant) AuthMethods(ctx context.Context, id string) ([]string, error) {
	if err := f.check(ctx, "AuthMethods"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Methods[id]...), nil
}

// UpdateUser replaces the stored user with the same ID (used by demo Sync now).
func (f *FakeTenant) UpdateUser(u User) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.Users {
		if f.Users[i].ID == u.ID {
			f.Users[i] = u
			return
		}
	}
	f.Users = append(f.Users, u)
}

// The Writer side keeps Graph's semantics that the onboarding job relies on:
// a license needs a usage location and a free unit, the assignment is all or
// nothing, a license or membership already present is not an error, and
// missing objects answer as Graph's 404 would. IDs are not checked as GUIDs,
// so demo data can use readable IDs.

// fakeGraphError is a refusal shaped like Graph's.
func fakeGraphError(method, path string, status int, code, msg string) *GraphError {
	return &GraphError{Method: method, Path: path, Status: status, Code: code, Message: msg}
}

func fakeNotFound(method, path, id string) *GraphError {
	return fakeGraphError(method, path, http.StatusNotFound, "Request_ResourceNotFound",
		"Resource '"+id+"' does not exist or one of its queried reference-property objects are not present.")
}

// userIndex finds a user by ID; -1 when none. f.mu must be held.
func (f *FakeTenant) userIndex(id string) int {
	for i := range f.Users {
		if id != "" && strings.EqualFold(f.Users[i].ID, id) {
			return i
		}
	}
	return -1
}

// skuIndex finds a SKU by ID; -1 when none. f.mu must be held.
func (f *FakeTenant) skuIndex(id string) int {
	for i := range f.Skus {
		if id != "" && strings.EqualFold(f.Skus[i].ID, id) {
			return i
		}
	}
	return -1
}

// group finds a group in the catalogue, then among memberships. f.mu must
// be held.
func (f *FakeTenant) group(id string) (Group, bool) {
	for _, g := range f.CloudGroups {
		if id != "" && strings.EqualFold(g.ID, id) {
			return g, true
		}
	}
	for _, gs := range f.Groups {
		for _, g := range gs {
			if id != "" && strings.EqualFold(g.ID, id) {
				return g, true
			}
		}
	}
	return Group{}, false
}

func (f *FakeTenant) SubscribedSkus(ctx context.Context) ([]Sku, error) {
	if err := f.check(ctx, "SubscribedSkus"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Sku, len(f.Skus))
	for i, s := range f.Skus {
		s.Plans = append([]Plan(nil), s.Plans...)
		out[i] = s
	}
	return out, nil
}

func (f *FakeTenant) AssignLicenses(ctx context.Context, userID string, add []LicenseAssignment, removeSkuIDs []string) error {
	if err := f.check(ctx, "AssignLicenses"); err != nil {
		return err
	}
	if len(add) == 0 && len(removeSkuIDs) == 0 {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	path := "/users/" + userID + "/assignLicense"
	bad := func(msg string) *GraphError {
		return fakeGraphError(http.MethodPost, path, http.StatusBadRequest, "Request_BadRequest", msg)
	}
	ui := f.userIndex(userID)
	if ui < 0 {
		return fakeNotFound(http.MethodPost, path, userID)
	}
	u := &f.Users[ui]
	has := func(sku string) int {
		for i, l := range u.Licenses {
			if strings.EqualFold(l.SkuID, sku) {
				return i
			}
		}
		return -1
	}
	// Check everything first: Graph applies all of it or none.
	need := map[int]int{}
	for _, a := range add {
		si := f.skuIndex(a.SkuID)
		if si < 0 {
			return bad("License " + a.SkuID + " does not correspond to a valid company License.")
		}
		if has(a.SkuID) < 0 {
			need[si]++
		}
	}
	if len(add) > 0 && strings.TrimSpace(u.UsageLocation) == "" {
		return &LicenseError{Reason: ErrNoUsageLocation, Err: bad("License assignment cannot be done for user with invalid usage location.")}
	}
	for si, n := range need {
		if f.Skus[si].Available() < n {
			return &LicenseError{Reason: ErrNoLicensesAvailable,
				Err: bad("License assignment failed because there are not enough licenses for " + f.Skus[si].PartNumber + " (" + f.Skus[si].ID + ").")}
		}
	}
	for _, r := range removeSkuIDs {
		if i := has(r); i >= 0 && u.Licenses[i].ViaGroup {
			return bad("User license is inherited from a group membership and it cannot be removed directly from the user.")
		}
	}
	for _, r := range removeSkuIDs {
		if i := has(r); i >= 0 {
			u.Licenses = append(u.Licenses[:i:i], u.Licenses[i+1:]...)
			if si := f.skuIndex(r); si >= 0 && f.Skus[si].Consumed > 0 {
				f.Skus[si].Consumed--
			}
		}
	}
	for _, a := range add {
		plans := append([]string(nil), a.DisabledPlans...)
		if i := has(a.SkuID); i >= 0 {
			u.Licenses[i].DisabledPlans = plans
			continue
		}
		si := f.skuIndex(a.SkuID)
		f.Skus[si].Consumed++
		u.Licenses = append(u.Licenses, License{SkuID: f.Skus[si].ID, SkuPartNumber: f.Skus[si].PartNumber, DisabledPlans: plans})
	}
	return nil
}

func (f *FakeTenant) SetUsageLocation(ctx context.Context, userID, location string) error {
	if err := f.check(ctx, "SetUsageLocation"); err != nil {
		return err
	}
	loc, err := usageLocation(location)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ui := f.userIndex(userID)
	if ui < 0 {
		return fakeNotFound(http.MethodPatch, "/users/"+userID, userID)
	}
	f.Users[ui].UsageLocation = loc
	return nil
}

func (f *FakeTenant) GroupByID(ctx context.Context, id string) (*Group, error) {
	if err := f.check(ctx, "GroupByID"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if g, ok := f.group(id); ok {
		return &g, nil
	}
	return nil, nil
}

func (f *FakeTenant) FindGroups(ctx context.Context, text string) ([]Group, error) {
	if err := f.check(ctx, "FindGroups"); err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Group
	for _, g := range f.CloudGroups {
		if strings.HasPrefix(strings.ToLower(g.DisplayName), strings.ToLower(text)) {
			out = append(out, g)
		}
	}
	sortGroups(out)
	if len(out) > MaxFoundGroups {
		out = out[:MaxFoundGroups]
	}
	return out, nil
}

func (f *FakeTenant) AddGroupMember(ctx context.Context, groupID, userID string) error {
	if err := f.check(ctx, "AddGroupMember"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	path := "/groups/" + groupID + "/members/$ref"
	g, ok := f.group(groupID)
	if !ok {
		return fakeNotFound(http.MethodPost, path, groupID)
	}
	ui := f.userIndex(userID)
	if ui < 0 {
		return fakeNotFound(http.MethodPost, path, userID)
	}
	userID = f.Users[ui].ID // the Groups key
	if f.Groups == nil {
		f.Groups = map[string][]Group{}
	}
	for _, m := range f.Groups[userID] {
		if strings.EqualFold(m.ID, groupID) {
			return nil
		}
	}
	f.Groups[userID] = append(f.Groups[userID], g)
	return nil
}

func (f *FakeTenant) RemoveGroupMember(ctx context.Context, groupID, userID string) error {
	if err := f.check(ctx, "RemoveGroupMember"); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if ui := f.userIndex(userID); ui >= 0 {
		userID = f.Users[ui].ID // the Groups key
	}
	gs := f.Groups[userID]
	for i, m := range gs {
		if strings.EqualFold(m.ID, groupID) {
			f.Groups[userID] = append(gs[:i:i], gs[i+1:]...)
			return nil
		}
	}
	return nil
}

var (
	_ Tenant = (*FakeTenant)(nil)
	_ Writer = (*FakeTenant)(nil)
)
