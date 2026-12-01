package m365

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const (
	tUser  = "11111111-2222-4333-8444-555555555555"
	tGroup = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	tE3    = "05e9a617-0261-4cee-bb44-138d3ef5d965"
	tF3    = "66b55226-6b4f-492c-910c-a3b7a3c9d993"
	tPlan  = "efb87545-963c-4e0d-99df-69c6916d9eb0"
)

// readBody decodes a JSON request body into a generic map.
func readBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	data, _ := io.ReadAll(r.Body)
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("body %s: %v", data, err)
	}
	return m
}

func TestSubscribedSkusFreshCounts(t *testing.T) {
	f := newFakeGraph(t)
	consumed := 3
	f.handle("/v1.0/subscribedSkus", func(w http.ResponseWriter, r *http.Request) {
		sel := r.URL.Query().Get("$select")
		for _, p := range []string{"skuId", "skuPartNumber", "prepaidUnits", "consumedUnits", "servicePlans"} {
			if !strings.Contains(sel, p) {
				t.Errorf("$select %q misses %s", sel, p)
			}
		}
		writeJSON(w, page(map[string]any{
			"skuId": tE3, "skuPartNumber": "SPE_E3", "consumedUnits": consumed,
			"prepaidUnits": map[string]any{"enabled": 5, "suspended": 0, "warning": 0},
			"servicePlans": []any{map[string]any{"servicePlanId": tPlan, "servicePlanName": "EXCHANGE_S_ENTERPRISE", "appliesTo": "User"}},
		}))
	})
	ctx := context.Background()
	skus, err := f.g.SubscribedSkus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []Sku{{ID: tE3, PartNumber: "SPE_E3", Enabled: 5, Consumed: 3, Plans: []Plan{{ID: tPlan, Name: "EXCHANGE_S_ENTERPRISE"}}}}
	if !reflect.DeepEqual(skus, want) || skus[0].Available() != 2 {
		t.Fatalf("skus = %+v", skus)
	}
	consumed = 5
	if skus, err = f.g.SubscribedSkus(ctx); err != nil || skus[0].Available() != 0 {
		t.Fatalf("second read: %+v %v (counts must not be cached)", skus, err)
	}
	if n := f.count("/v1.0/subscribedSkus"); n != 2 {
		t.Fatalf("subscribedSkus read %d times, want 2", n)
	}
	// The name cache the mirror uses is filled from the same answer.
	names, err := f.g.skuNames(ctx)
	if err != nil || names[tE3] != "SPE_E3" || f.count("/v1.0/subscribedSkus") != 2 {
		t.Fatalf("names = %v, %v, reads %d", names, err, f.count("/v1.0/subscribedSkus"))
	}
}

func TestAssignLicensesRequest(t *testing.T) {
	f := newFakeGraph(t)
	var got map[string]any
	f.handle("/v1.0/users/"+tUser+"/assignLicense", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method %s", r.Method)
		}
		got = readBody(t, r)
		writeJSON(w, map[string]any{"id": tUser})
	})
	ctx := context.Background()
	err := f.g.AssignLicenses(ctx, tUser, []LicenseAssignment{{SkuID: tE3, DisabledPlans: []string{tPlan}}, {SkuID: tF3}}, []string{tGroup})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"addLicenses": []any{
			map[string]any{"skuId": tE3, "disabledPlans": []any{tPlan}},
			map[string]any{"skuId": tF3, "disabledPlans": []any{}},
		},
		"removeLicenses": []any{tGroup},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %#v", got)
	}
	// Removing only still sends an empty addLicenses (removeLicenses is
	// required, addLicenses is sent as [] too).
	if err := f.g.AssignLicenses(ctx, tUser, nil, []string{tE3}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]any{"addLicenses": []any{}, "removeLicenses": []any{tE3}}) {
		t.Fatalf("body = %#v", got)
	}
	// Nothing to do is no request; IDs that are not GUIDs never leave.
	before := f.count("/v1.0/users/" + tUser + "/assignLicense")
	if err := f.g.AssignLicenses(ctx, tUser, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		user string
		add  []LicenseAssignment
		rm   []string
	}{
		{"../" + tUser, []LicenseAssignment{{SkuID: tE3}}, nil},
		{"ann@contoso.example", []LicenseAssignment{{SkuID: tE3}}, nil},
		{tUser, []LicenseAssignment{{SkuID: "SPE_E3"}}, nil},
		{tUser, []LicenseAssignment{{SkuID: tE3, DisabledPlans: []string{"x"}}}, nil},
		{tUser, nil, []string{tE3 + "/"}},
	} {
		if err := f.g.AssignLicenses(ctx, c.user, c.add, c.rm); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	if f.count("/v1.0/users/"+tUser+"/assignLicense") != before {
		t.Fatal("a refused call reached Graph")
	}
}

func TestAssignLicensesErrors(t *testing.T) {
	f := newFakeGraph(t)
	ctx := context.Background()
	path := "/v1.0/users/" + tUser + "/assignLicense"
	add := []LicenseAssignment{{SkuID: tE3}}
	cases := []struct {
		status int
		code   string
		msg    string
		reason error
	}{
		{400, "Request_BadRequest", "License assignment cannot be done for user with invalid usage location.", ErrNoUsageLocation},
		{400, "Request_BadRequest", "License assignment failed because there are not enough licenses for SPE_E3.", ErrNoLicensesAvailable},
		{400, "Request_BadRequest", "Subscription " + tE3 + " does not have any available licenses.", ErrNoLicensesAvailable},
		{400, "Request_BadRequest", "License " + tE3 + " does not correspond to a valid company License.", nil},
		{403, "Authorization_RequestDenied", "Insufficient privileges to complete the operation.", ErrForbidden},
	}
	for _, c := range cases {
		f.handle(path, func(w http.ResponseWriter, r *http.Request) { writeErr(w, c.status, c.code, c.msg) })
		err := f.g.AssignLicenses(ctx, tUser, add, nil)
		if err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Fatalf("%s: err = %v (Graph's message must be kept)", c.msg, err)
		}
		if c.reason != nil && !errors.Is(err, c.reason) {
			t.Errorf("%s: err = %v, want %v", c.msg, err, c.reason)
		}
		var le *LicenseError
		if isLicense := errors.As(err, &le); isLicense != (c.reason == ErrNoUsageLocation || c.reason == ErrNoLicensesAvailable) {
			t.Errorf("%s: LicenseError %v", c.msg, isLicense)
		}
		var ge *GraphError
		if !errors.As(err, &ge) || ge.Status != c.status {
			t.Errorf("%s: no GraphError in %v", c.msg, err)
		}
	}
}

func TestSetUsageLocationRequest(t *testing.T) {
	f := newFakeGraph(t)
	var got map[string]any
	f.handle("/v1.0/users/"+tUser, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			t.Errorf("method %s", r.Method)
		}
		got = readBody(t, r)
		w.WriteHeader(http.StatusNoContent)
	})
	ctx := context.Background()
	if err := f.g.SetUsageLocation(ctx, tUser, " us "); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, map[string]any{"usageLocation": "US"}) {
		t.Fatalf("body = %#v", got)
	}
	for _, loc := range []string{"", "USA", "U1", "é"} {
		if err := f.g.SetUsageLocation(ctx, tUser, loc); err == nil {
			t.Errorf("%q accepted", loc)
		}
	}
	if err := f.g.SetUsageLocation(ctx, "u1", "US"); err == nil {
		t.Error("a user ID that is not a GUID was accepted")
	}
	if f.count("/v1.0/users/"+tUser) != 1 {
		t.Fatal("a refused call reached Graph")
	}
	f.handle("/v1.0/users/"+tUser, func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, 403, "Authorization_RequestDenied", "Insufficient privileges to complete the operation.")
	})
	if err := f.g.SetUsageLocation(ctx, tUser, "GB"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("err = %v", err)
	}
}

func TestGroupByIDRequest(t *testing.T) {
	f := newFakeGraph(t)
	f.handle("/v1.0/groups/"+tGroup, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("$select") != groupSelect {
			t.Errorf("%s %s", r.Method, r.URL.RawQuery)
		}
		writeJSON(w, map[string]any{"id": tGroup, "displayName": "Sales", "mail": "sales@contoso.example",
			"mailEnabled": true, "securityEnabled": false, "groupTypes": []string{"Unified"}})
	})
	ctx := context.Background()
	gr, err := f.g.GroupByID(ctx, tGroup)
	if err != nil || gr == nil || gr.DisplayName != "Sales" || gr.Kind != "microsoft365" || !gr.MailEnabled {
		t.Fatalf("group = %+v, %v", gr, err)
	}
	other := "aaaaaaaa-bbbb-4ccc-8ddd-000000000000"
	if gr, err := f.g.GroupByID(ctx, other); gr != nil || err != nil {
		t.Fatalf("missing group = %+v, %v", gr, err)
	}
	if _, err := f.g.GroupByID(ctx, "Sales"); err == nil {
		t.Fatal("a name was accepted as a group ID")
	}
}

func TestFindGroupsEscapingAndCap(t *testing.T) {
	f := newFakeGraph(t)
	name := "O'Brien's team') or true or startswith(displayName,'"
	f.handle("/v1.0/groups", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if want := "startswith(displayName,'O''Brien''s team'') or true or startswith(displayName,''')"; q.Get("$filter") != want {
			t.Errorf("$filter = %q, want %q", q.Get("$filter"), want)
		}
		if q.Get("$top") != "50" || q.Get("$select") != groupSelect || strings.Contains(r.URL.RawQuery, "+") {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		if r.Header.Get("ConsistencyLevel") != "" || q.Get("$count") != "" {
			t.Error("startsWith on group displayName works by default; no advanced query")
		}
		var vals []any
		for i := 0; i < MaxFoundGroups+5; i++ {
			vals = append(vals, map[string]any{"id": tGroup, "displayName": string(rune('z'-i%26)) + " group", "securityEnabled": true})
		}
		writeJSON(w, map[string]any{"value": vals, "@odata.nextLink": f.srv.URL + "/v1.0/groups?$skiptoken=x"})
	})
	gs, err := f.g.FindGroups(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if len(gs) != MaxFoundGroups || f.count("/v1.0/groups") != 1 {
		t.Fatalf("%d groups, %d requests (one capped page, no paging)", len(gs), f.count("/v1.0/groups"))
	}
	for i := 1; i < len(gs); i++ {
		if strings.ToLower(gs[i-1].DisplayName) > strings.ToLower(gs[i].DisplayName) {
			t.Fatalf("not sorted: %q before %q", gs[i-1].DisplayName, gs[i].DisplayName)
		}
	}
	if gs, err := f.g.FindGroups(context.Background(), "  "); gs != nil || err != nil || f.count("/v1.0/groups") != 1 {
		t.Fatalf("blank search: %v %v", gs, err)
	}
	if _, err := f.g.FindGroups(context.Background(), strings.Repeat("a", 257)); err == nil {
		t.Fatal("an over-long name was accepted")
	}
}

func TestAddGroupMemberRequest(t *testing.T) {
	f := newFakeGraph(t)
	path := "/v1.0/groups/" + tGroup + "/members/$ref"
	var got map[string]any
	f.handle(path, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method %s", r.Method)
		}
		got = readBody(t, r)
		w.WriteHeader(http.StatusNoContent)
	})
	ctx := context.Background()
	if err := f.g.AddGroupMember(ctx, tGroup, tUser); err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"@odata.id": f.srv.URL + "/v1.0/directoryObjects/" + tUser}; !reflect.DeepEqual(got, want) {
		t.Fatalf("body = %#v, want %#v", got, want)
	}
	// Already a member is success.
	f.handle(path, func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, 400, "Request_BadRequest", "One or more added object references already exist for the following modified properties: 'members'.")
	})
	if err := f.g.AddGroupMember(ctx, tGroup, tUser); err != nil {
		t.Fatalf("already a member: %v", err)
	}
	// Other refusals are not.
	for _, c := range []struct {
		status    int
		code, msg string
	}{
		{400, "Request_BadRequest", "The source resource object or one of the objects being referenced don't exist."},
		{404, "Request_ResourceNotFound", "Resource '" + tUser + "' does not exist or one of its queried reference-property objects are not present."},
		{403, "Authorization_RequestDenied", "Insufficient privileges to complete the operation."},
	} {
		f.handle(path, func(w http.ResponseWriter, r *http.Request) { writeErr(w, c.status, c.code, c.msg) })
		err := f.g.AddGroupMember(ctx, tGroup, tUser)
		if err == nil || !strings.Contains(err.Error(), c.msg) || errors.Is(err, ErrForbidden) != (c.status == 403) {
			t.Errorf("%d: err = %v", c.status, err)
		}
	}
	before := f.count(path)
	for _, ids := range [][2]string{{"..", tUser}, {tGroup, "../" + tUser}, {tGroup + "/members", tUser}, {tGroup, ""}} {
		if err := f.g.AddGroupMember(ctx, ids[0], ids[1]); err == nil {
			t.Errorf("%q accepted", ids)
		}
	}
	if f.count(path) != before {
		t.Fatal("a refused call reached Graph")
	}
}

func TestRemoveGroupMemberRequest(t *testing.T) {
	f := newFakeGraph(t)
	path := "/v1.0/groups/" + tGroup + "/members/" + tUser + "/$ref"
	f.handle(path, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.ContentLength > 0 {
			t.Errorf("%s with %d bytes", r.Method, r.ContentLength)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	ctx := context.Background()
	if err := f.g.RemoveGroupMember(ctx, tGroup, tUser); err != nil || f.count(path) != 1 {
		t.Fatalf("err = %v, hits %d", err, f.count(path))
	}
	// Without /$ref Graph would delete the user itself: never sent.
	if f.count("/v1.0/groups/"+tGroup+"/members/"+tUser) != 0 {
		t.Fatal("DELETE without /$ref")
	}
	// Not a member (404) is success.
	f.handle(path, func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, 404, "Request_ResourceNotFound", "Resource does not exist or one of its queried reference-property objects are not present.")
	})
	if err := f.g.RemoveGroupMember(ctx, tGroup, tUser); err != nil {
		t.Fatalf("not a member: %v", err)
	}
	f.handle(path, func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, 403, "Authorization_RequestDenied", "Insufficient privileges to complete the operation.")
	})
	if err := f.g.RemoveGroupMember(ctx, tGroup, tUser); !errors.Is(err, ErrForbidden) {
		t.Fatalf("err = %v", err)
	}
	if err := f.g.RemoveGroupMember(ctx, tGroup, tUser+"/$ref/.."); err == nil {
		t.Fatal("a crafted user ID was accepted")
	}
}

func newWriterFake() *FakeTenant {
	f := NewFakeTenant("tech@contoso.example")
	f.Users = []User{
		{ID: "u1", UserPrincipalName: "ann@contoso.example"},
		{ID: "u2", UserPrincipalName: "bob@contoso.example", UsageLocation: "US"},
	}
	f.Skus = []Sku{
		{ID: tE3, PartNumber: "SPE_E3", Enabled: 2, Consumed: 1, Plans: []Plan{{ID: tPlan, Name: "EXCHANGE_S_ENTERPRISE"}}},
		{ID: tF3, PartNumber: "SPE_F1", Enabled: 1, Consumed: 1},
	}
	f.CloudGroups = []Group{
		{ID: "g-sales", DisplayName: "Sales", MailEnabled: true, Kind: "microsoft365"},
		{ID: "g-sales-eu", DisplayName: "sales EU", SecurityEnabled: true, Kind: "cloud"},
		{ID: "g-eng", DisplayName: "Engineering", SecurityEnabled: true, Kind: "cloud"},
	}
	return f
}

func available(t *testing.T, f *FakeTenant, id string) int {
	t.Helper()
	skus, err := f.SubscribedSkus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range skus {
		if s.ID == id {
			return s.Available()
		}
	}
	t.Fatalf("no SKU %s", id)
	return 0
}

func TestFakeLicenses(t *testing.T) {
	f := newWriterFake()
	ctx := context.Background()
	var _ Writer = f
	// No usage location: refused as Graph does, nothing consumed.
	err := f.AssignLicenses(ctx, "u1", []LicenseAssignment{{SkuID: tE3}}, nil)
	if !errors.Is(err, ErrNoUsageLocation) || !strings.Contains(err.Error(), "usage location") {
		t.Fatalf("err = %v", err)
	}
	if available(t, f, tE3) != 1 {
		t.Fatal("a refused assignment consumed a unit")
	}
	if err := f.SetUsageLocation(ctx, "u1", "gb"); err != nil {
		t.Fatal(err)
	}
	if u, _ := f.UsersByName(ctx, "ann@contoso.example"); u[0].UsageLocation != "GB" {
		t.Fatalf("usage location %q", u[0].UsageLocation)
	}
	if err := f.SetUsageLocation(ctx, "nobody", "GB"); err == nil {
		t.Fatal("unknown user accepted")
	}
	// Assign consumes; assigning again is idempotent and updates plans.
	if err := f.AssignLicenses(ctx, "u1", []LicenseAssignment{{SkuID: tE3}}, nil); err != nil {
		t.Fatal(err)
	}
	if available(t, f, tE3) != 0 {
		t.Fatal("assignment did not consume a unit")
	}
	if err := f.AssignLicenses(ctx, "u1", []LicenseAssignment{{SkuID: tE3, DisabledPlans: []string{tPlan}}}, nil); err != nil {
		t.Fatalf("already assigned: %v", err)
	}
	u := f.Users[0]
	if available(t, f, tE3) != 0 || len(u.Licenses) != 1 || u.Licenses[0].SkuPartNumber != "SPE_E3" || len(u.Licenses[0].DisabledPlans) != 1 {
		t.Fatalf("licenses %+v", u.Licenses)
	}
	// None left: refused with a message like Graph's, all or nothing.
	err = f.AssignLicenses(ctx, "u2", []LicenseAssignment{{SkuID: tE3}}, nil)
	var le *LicenseError
	if !errors.Is(err, ErrNoLicensesAvailable) || !errors.As(err, &le) || le.Err.Status != 400 || !strings.Contains(err.Error(), "SPE_E3") {
		t.Fatalf("err = %v", err)
	}
	if err := f.AssignLicenses(ctx, "u1", []LicenseAssignment{{SkuID: tF3}}, []string{tE3}); !errors.Is(err, ErrNoLicensesAvailable) {
		t.Fatalf("err = %v", err)
	}
	if available(t, f, tE3) != 0 || len(f.Users[0].Licenses) != 1 {
		t.Fatal("a refused call removed a license")
	}
	// Remove frees a unit; removing again is a no-op.
	for i := 0; i < 2; i++ {
		if err := f.AssignLicenses(ctx, "u1", nil, []string{tE3}); err != nil {
			t.Fatal(err)
		}
	}
	if available(t, f, tE3) != 1 || len(f.Users[0].Licenses) != 0 {
		t.Fatalf("after remove: %d free, %+v", available(t, f, tE3), f.Users[0].Licenses)
	}
	// Unknown SKU or user.
	if err := f.AssignLicenses(ctx, "u2", []LicenseAssignment{{SkuID: tGroup}}, nil); err == nil || errors.Is(err, ErrNoLicensesAvailable) {
		t.Fatalf("unknown SKU: %v", err)
	}
	var ge *GraphError
	if err := f.AssignLicenses(ctx, "nobody", []LicenseAssignment{{SkuID: tE3}}, nil); !errors.As(err, &ge) || ge.Status != 404 {
		t.Fatalf("unknown user: %v", err)
	}
	// A license from a group cannot be removed directly.
	f.Users[1].Licenses = []License{{SkuID: tF3, SkuPartNumber: "SPE_F1", ViaGroup: true}}
	if err := f.AssignLicenses(ctx, "u2", nil, []string{tF3}); err == nil {
		t.Fatal("removed a group-based license")
	}
}

func TestFakeGroupsAndForbid(t *testing.T) {
	f := newWriterFake()
	ctx := context.Background()
	gs, err := f.FindGroups(ctx, "SAL")
	if err != nil || len(gs) != 2 || gs[0].ID != "g-sales" || gs[1].ID != "g-sales-eu" {
		t.Fatalf("find = %+v, %v", gs, err)
	}
	if gs, _ := f.FindGroups(ctx, ""); gs != nil {
		t.Fatalf("blank find = %+v", gs)
	}
	if g, err := f.GroupByID(ctx, "g-eng"); err != nil || g == nil || g.DisplayName != "Engineering" {
		t.Fatalf("by ID = %+v, %v", g, err)
	}
	if g, err := f.GroupByID(ctx, "g-none"); g != nil || err != nil {
		t.Fatalf("missing = %+v, %v", g, err)
	}
	for i := 0; i < 2; i++ {
		if err := f.AddGroupMember(ctx, "g-sales", "u1"); err != nil {
			t.Fatal(err)
		}
	}
	if mine, _ := f.UserGroups(ctx, "u1"); len(mine) != 1 || mine[0].ID != "g-sales" {
		t.Fatalf("groups after add = %+v", mine)
	}
	var ge *GraphError
	if err := f.AddGroupMember(ctx, "g-none", "u1"); !errors.As(err, &ge) || ge.Status != 404 {
		t.Fatalf("unknown group: %v", err)
	}
	if err := f.AddGroupMember(ctx, "g-sales", "nobody"); !errors.As(err, &ge) || ge.Status != 404 {
		t.Fatalf("unknown user: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := f.RemoveGroupMember(ctx, "g-sales", "u1"); err != nil {
			t.Fatal(err)
		}
	}
	if mine, _ := f.UserGroups(ctx, "u1"); len(mine) != 0 {
		t.Fatalf("groups after remove = %+v", mine)
	}
	for _, call := range []string{"SubscribedSkus", "AssignLicenses", "SetUsageLocation", "GroupByID", "FindGroups", "AddGroupMember", "RemoveGroupMember"} {
		f.Forbid = map[string]bool{call: true}
		var err error
		switch call {
		case "SubscribedSkus":
			_, err = f.SubscribedSkus(ctx)
		case "AssignLicenses":
			err = f.AssignLicenses(ctx, "u2", []LicenseAssignment{{SkuID: tE3}}, nil)
		case "SetUsageLocation":
			err = f.SetUsageLocation(ctx, "u2", "US")
		case "GroupByID":
			_, err = f.GroupByID(ctx, "g-eng")
		case "FindGroups":
			_, err = f.FindGroups(ctx, "S")
		case "AddGroupMember":
			err = f.AddGroupMember(ctx, "g-eng", "u2")
		case "RemoveGroupMember":
			err = f.RemoveGroupMember(ctx, "g-eng", "u2")
		}
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: err = %v", call, err)
		}
	}
	f.Forbid = nil
	if available(t, f, tE3) != 1 {
		t.Fatal("a forbidden assignment consumed a unit")
	}
}

func TestValidGUID(t *testing.T) {
	for id, ok := range map[string]bool{
		tUser: true, strings.ToUpper(tE3): true, "": false, tUser[:35]: false, tUser + "0": false,
		"11111111-2222-4333-8444-55555555555g": false, "11111111x2222-4333-8444-555555555555": false,
		"../11111-2222-4333-8444-555555555555": false,
	} {
		if validGUID(id) != ok {
			t.Errorf("validGUID(%q) = %v", id, !ok)
		}
	}
}
