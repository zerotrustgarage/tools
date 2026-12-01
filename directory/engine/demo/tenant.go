package demo

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/zerotrustgarage/tools/directory/engine/ad"
	"github.com/zerotrustgarage/tools/directory/engine/dirsync"
	"github.com/zerotrustgarage/tools/directory/engine/exonprem"
	"github.com/zerotrustgarage/tools/directory/engine/m365"
)

// Demo Microsoft 365 scenarios (fictional), each visible in the mirror pane.
const (
	// WaitingUser's title changed in AD after the last sync: "waiting for sync".
	WaitingUser = "Ivan Petrov"
	// OutOfStepUser's cloud title differs although the last sync came after
	// the AD change: "out of step".
	OutOfStepUser = "Elio Brandt"
	// ConflictUser has a duplicate proxyAddresses provisioning error: one of
	// its addresses is held by a cloud-only mailbox.
	ConflictUser = "Jade Mbeki"
	// PossibleMatchUser is a new starter not yet synced; a cloud-only
	// account with the same UPN exists: "possible match".
	PossibleMatchUser = "Farah Haddad"
	// CloudAccount is the demo technician's Microsoft 365 account.
	CloudAccount = "ztg.tech@contoso-labs.example"
)

// LastSync is the demo tenant's last sync cycle.
var LastSync = Now.Add(-25 * time.Minute)

// e3 is Microsoft 365 E3's documented SKU (subscribedSkus skuPartNumber SPE_E3).
var e3 = m365.License{SkuID: "05e9a617-0261-4cee-bb44-138d3ef5d965", SkuPartNumber: "SPE_E3"}

// Demo SKUs (IDs and plan names from Microsoft's licensing service plan
// reference). E3 has a few free units; Visio Plan 2 is exhausted, so a
// template that needs it is blocked by the onboarding check.
const (
	SkuPowerBIPro = "f8a1db68-be16-40ed-86d5-cb42ce701560"
	SkuVisio      = "c5928f49-12ba-48f7-ada3-0d743a3601d5"
	// E3Free is the number of unassigned E3 licenses in a new demo tenant.
	E3Free = 4
)

// Demo cloud-only groups (the catalogue FindGroups and GroupByID search).
const (
	GroupFinanceReporting = "c10d6000-0000-4000-8000-000000000001"
	GroupPlant2           = "c10d6000-0000-4000-8000-000000000002"
	GroupSalesPipeline    = "c10d6000-0000-4000-8000-000000000003"
	GroupAllCompany       = "c10d6000-0000-4000-8000-000000000004"
	GroupHelpdeskAdmins   = "c10d6000-0000-4000-8000-000000000005"
	GroupDesignReviews    = "c10d6000-0000-4000-8000-000000000006"
)

// RemoteRoutingDomain is the demo tenant's mail routing domain for hybrid
// remote mailboxes.
const RemoteRoutingDomain = "contosolabs.mail.onmicrosoft.com"

func cloudGroups() map[string]m365.Group {
	return map[string]m365.Group{
		GroupFinanceReporting: {ID: GroupFinanceReporting, DisplayName: "Finance Reporting", SecurityEnabled: true, Kind: "cloud"},
		GroupPlant2: {ID: GroupPlant2, DisplayName: "Plant 2 Engineering", Mail: "plant2@contoso-labs.example", MailEnabled: true,
			Kind: "microsoft365"},
		GroupSalesPipeline: {ID: GroupSalesPipeline, DisplayName: "Sales Pipeline Readers", SecurityEnabled: true, Kind: "cloud"},
		GroupAllCompany: {ID: GroupAllCompany, DisplayName: "Contoso Labs (all company)", Mail: "allcompany@contoso-labs.example",
			MailEnabled: true, Kind: "microsoft365"},
		GroupHelpdeskAdmins: {ID: GroupHelpdeskAdmins, DisplayName: "Helpdesk Administrators (role-assignable)", SecurityEnabled: true, Kind: "role"},
		GroupDesignReviews:  {ID: GroupDesignReviews, DisplayName: "Design Reviews", SecurityEnabled: true, Kind: "cloud"},
	}
}

// SyncScope is the demo's sync scope: the Staff and Leavers OUs. The Admins
// OU (the Tier 0 admin and the demo technician) is outside it.
func SyncScope() []string {
	return []string{"OU=Staff,OU=Contoso Labs," + Base, "OU=Leavers,OU=Contoso Labs," + Base}
}

// NewMailboxer is the demo's on-premises Exchange: an Exchange organization
// without servers, managed with the Exchange management tools (model C).
func NewMailboxer() *exonprem.Fake {
	return &exonprem.Fake{D: exonprem.Detection{Model: exonprem.ModelHybridTools, Organization: "Contoso Labs",
		Note: "Demo: an Exchange organization with no servers left; the Exchange management tools on srv-file01 run Enable-RemoteMailbox."}}
}

func cloudID(n int) string { return fmt.Sprintf("c10d0000-0000-4000-8000-%012d", n) }

func ptr[T any](v T) *T { return &v }

// NewTenant returns a fictional Microsoft 365 tenant mirroring dir: every
// user in the Staff and Leavers OUs is synced (immutable ID from objectGUID)
// except PossibleMatchUser; the Admins OU (the Tier 0 admin and the demo
// technician) is outside the sync scope.
func NewTenant(dir *ad.FakeClient) *m365.FakeTenant {
	ctx := context.Background()
	t := m365.NewFakeTenant(CloudAccount)
	t.Org = m365.Organization{ID: "c10d0000-0000-4000-8000-000000000000", DisplayName: "Contoso Labs", OnPremisesSyncEnabled: true,
		OnPremisesLastSyncDateTime: ptr(LastSync), VerifiedDomains: []string{"contoso-labs.example"}}
	cg := cloudGroups()
	for _, id := range []string{GroupFinanceReporting, GroupPlant2, GroupSalesPipeline, GroupAllCompany, GroupHelpdeskAdmins, GroupDesignReviews} {
		t.CloudGroups = append(t.CloudGroups, cg[id])
	}
	res, _ := dir.Search(ctx, ad.SearchRequest{Class: ad.ClassUser, Limit: 5000})
	upns := map[string]string{}
	for _, o := range res.Objects {
		upns[strings.ToLower(o.DN)] = o.First("userprincipalname")
	}
	staff := "OU=Staff,OU=Contoso Labs," + Base
	leavers := "OU=Leavers,OU=Contoso Labs," + Base
	n := 0
	for _, o := range res.Objects {
		if hasClass(o, "computer") || !(ad.UnderDN(o.DN, staff) || ad.UnderDN(o.DN, leavers)) {
			continue
		}
		name := o.First("displayname")
		if name == PossibleMatchUser {
			continue
		}
		n++
		id, err := ad.ImmutableID(o.First("objectguid"))
		if err != nil {
			continue
		}
		created := ad.GeneralizedTime(o.First("whencreated")).Add(40 * time.Minute)
		u := m365.User{ID: cloudID(n), OnPremisesImmutableID: id, OnPremisesSyncEnabled: ptr(true), CreatedDateTime: &created,
			OnPremisesLastSyncDateTime: ptr(LastSync)}
		copyAttributes(o, upns[strings.ToLower(o.First("manager"))], &u)
		if t := ad.FileTime(o.First("lastlogontimestamp")); !t.IsZero() {
			u.LastSuccessfulSignIn = ptr(t.Add(-2 * time.Hour))
		}
		licensed := false
		var groups []m365.Group
		for _, g := range o.Values("memberof") {
			cn := strings.TrimPrefix(strings.SplitN(g, ",", 2)[0], "CN=")
			if cn == "M365 E3 Licensing" {
				licensed = true
			}
			groups = append(groups, m365.Group{ID: "g-" + strings.ToLower(strings.ReplaceAll(cn, " ", "-")), DisplayName: cn,
				SecurityEnabled: cn != "All Staff", MailEnabled: cn == "All Staff", OnPremisesSyncEnabled: true, Kind: "synced"})
		}
		if licensed {
			l := e3
			l.ViaGroup = true
			u.Licenses = []m365.License{l}
		}
		enabled := u.AccountEnabled != nil && *u.AccountEnabled
		if enabled {
			groups = append(groups, cg[GroupAllCompany])
		}
		methods := []string{"microsoftAuthenticator", "phone"}
		switch name {
		case OutOfStepUser:
			u.JobTitle = "Junior Design Engineer"
		case WaitingUser:
			u.JobTitle = "Sales Associate"
		case ConflictUser:
			bad := "smtp:" + strings.ToLower(o.First("samaccountname")) + "@contosolabs.mail.example"
			u.ProvisioningErrors = []m365.ProvisioningError{{Category: "PropertyConflict", PropertyName: "ProxyAddresses", Value: bad, Occurred: LastSync}}
			u.ProxyAddresses = without(u.ProxyAddresses, bad)
			methods = []string{"microsoftAuthenticator"}
		case "Avery Lindqvist", "Dana Ferreira", "Kofi Asante":
			methods = []string{"fido2", "microsoftAuthenticator", "windowsHelloForBusiness"}
		case "Gus Whitfield":
			methods = nil // no MFA method registered
		}
		switch o.First("department") {
		case "Engineering":
			if enabled {
				groups = append(groups, cg[GroupPlant2])
			}
		case "Sales":
			if enabled {
				groups = append(groups, cg[GroupSalesPipeline])
			}
		}
		if name == "Kofi Asante" {
			groups = append(groups, cg[GroupHelpdeskAdmins])
		}
		t.Users = append(t.Users, u)
		t.Groups[u.ID] = groups
		t.Methods[u.ID] = methods
		if ds := demoDevices(name); len(ds) > 0 {
			t.Devices[u.ID] = ds
		}
	}
	// A cloud-only account created in the admin center before the AD account.
	farah := m365.User{ID: cloudID(901), UserPrincipalName: "farah.haddad@contoso-labs.example", DisplayName: "Farah Haddad", GivenName: "Farah",
		Surname: "Haddad", Mail: "farah.haddad@contoso-labs.example", ProxyAddresses: []string{"SMTP:farah.haddad@contoso-labs.example"},
		JobTitle: "Process Engineer", UsageLocation: "US", AccountEnabled: ptr(true), CreatedDateTime: ptr(Now.AddDate(0, 0, -5)),
		Licenses: []m365.License{e3}}
	t.Users = append(t.Users, farah)
	t.Methods[farah.ID] = []string{"microsoftAuthenticator"}
	t.Groups[farah.ID] = []m365.Group{cg[GroupAllCompany]}
	// The cloud-only shared mailbox that holds ConflictUser's address.
	t.Users = append(t.Users, m365.User{ID: cloudID(902), UserPrincipalName: "sales.desk@contoso-labs.example", DisplayName: "Sales Desk",
		Mail: "sales.desk@contoso-labs.example", ProxyAddresses: []string{"SMTP:sales.desk@contoso-labs.example", "smtp:jade.mbeki@contosolabs.mail.example"},
		AccountEnabled: ptr(false), CreatedDateTime: ptr(Now.AddDate(-1, 0, 0))})
	e3Used := 0
	for _, u := range t.Users {
		for _, l := range u.Licenses {
			if l.SkuID == e3.SkuID {
				e3Used++
			}
		}
	}
	t.Skus = []m365.Sku{
		{ID: e3.SkuID, PartNumber: "SPE_E3", Enabled: e3Used + E3Free, Consumed: e3Used, Plans: []m365.Plan{
			{ID: "efb87545-963c-4e0d-99df-69c6916d9eb0", Name: "EXCHANGE_S_ENTERPRISE"},
			{ID: "5dbe027f-2339-4123-9542-606e4d348a72", Name: "SHAREPOINTENTERPRISE"},
			{ID: "57ff2da0-773e-42df-b2af-ffb7a2317929", Name: "TEAMS1"},
			{ID: "0feaeb32-d00e-4d66-bd5a-43b5b83db82c", Name: "MCOSTANDARD"},
			{ID: "7547a3fe-08ee-4ccb-b430-5077c5041653", Name: "YAMMER_ENTERPRISE"}}},
		{ID: SkuPowerBIPro, PartNumber: "POWER_BI_PRO", Enabled: 10, Consumed: 7},
		{ID: SkuVisio, PartNumber: "VISIOCLIENT", Enabled: 3, Consumed: 3},
	}
	return t
}

func demoDevices(name string) []m365.Device {
	seen := func(days int) *time.Time { return ptr(Now.AddDate(0, 0, -days)) }
	hybrid := func(n string, days int) m365.Device {
		return m365.Device{ID: "d-" + strings.ToLower(n), DisplayName: n, OperatingSystem: "Windows", TrustType: "ServerAd", IsManaged: true,
			IsCompliant: ptr(true), AccountEnabled: true, LastSignIn: seen(days)}
	}
	switch name {
	case "Avery Lindqvist":
		return []m365.Device{hybrid("WS-FIN-01", 1), {ID: "d-avery-phone", DisplayName: "Avery's iPhone", OperatingSystem: "iOS", TrustType: "Workplace",
			IsManaged: true, IsCompliant: ptr(true), AccountEnabled: true, LastSignIn: seen(0)}}
	case "Bea Okafor":
		return []m365.Device{hybrid("WS-FIN-02", 2)}
	case "Dana Ferreira":
		return []m365.Device{hybrid("WS-ENG-01", 0)}
	case "Elio Brandt":
		return []m365.Device{hybrid("WS-ENG-02", 75)}
	case "Hana Kowalski":
		return []m365.Device{{ID: "d-lt-sal-01", DisplayName: "LT-SAL-01", OperatingSystem: "Windows", TrustType: "AzureAd", IsManaged: true,
			IsCompliant: ptr(true), AccountEnabled: true, LastSignIn: seen(3)}}
	case "Ivan Petrov":
		return []m365.Device{{ID: "d-lt-sal-02", DisplayName: "LT-SAL-02", OperatingSystem: "Windows", TrustType: "AzureAd", IsManaged: true,
			IsCompliant: ptr(false), AccountEnabled: true, LastSignIn: seen(140)}}
	case "Kofi Asante":
		return []m365.Device{hybrid("WS-OPS-01", 1), {ID: "d-kofi-phone", DisplayName: "Pixel (Kofi)", OperatingSystem: "Android", TrustType: "Workplace",
			IsManaged: false, AccountEnabled: true, LastSignIn: seen(1)}}
	}
	return nil
}

// copyAttributes sets u's synced properties from o as Entra Connect's default
// rules would (the mirror's attribute mapping).
func copyAttributes(o ad.Object, managerUPN string, u *m365.User) {
	u.DisplayName, u.GivenName, u.Surname = o.First("displayname"), o.First("givenname"), o.First("sn")
	u.UserPrincipalName, u.Mail = o.First("userprincipalname"), o.First("mail")
	u.ProxyAddresses = append([]string(nil), o.Values("proxyaddresses")...)
	u.BusinessPhones = nil
	if p := o.First("telephonenumber"); p != "" {
		u.BusinessPhones = []string{p}
	}
	u.MobilePhone, u.JobTitle, u.Department, u.CompanyName = o.First("mobile"), o.First("title"), o.First("department"), o.First("company")
	u.OfficeLocation, u.StreetAddress, u.City, u.State = o.First("physicaldeliveryofficename"), o.First("streetaddress"), o.First("l"), o.First("st")
	u.PostalCode, u.EmployeeID = o.First("postalcode"), o.First("employeeid")
	u.Country = o.First("co")
	if u.Country == "" {
		u.Country = o.First("c")
	}
	if l := o.First("msexchusagelocation"); l != "" {
		u.UsageLocation = l
	}
	u.OnPremisesExtensionAttrs = map[string]string{}
	for i := 1; i <= 15; i++ {
		if v := o.First(fmt.Sprintf("extensionattribute%d", i)); v != "" {
			u.OnPremisesExtensionAttrs[fmt.Sprintf("extensionAttribute%d", i)] = v
		}
	}
	if n, err := strconv.ParseInt(o.First("useraccountcontrol"), 10, 64); err == nil {
		u.AccountEnabled = ptr(n&ad.UACAccountDisable == 0)
	}
	u.ManagerUPN = managerUPN
	u.OnPremisesSecurityIdentifier = o.First("objectsid")
	u.OnPremisesSamAccountName = o.First("samaccountname")
	u.OnPremisesUserPrincipalName = o.First("userprincipalname")
	u.OnPremisesDistinguishedName = o.DN
}

// NewSyncer returns a demo Connect Sync server. Sync now copies the AD
// object's synced attributes to its cloud user and moves the user's last sync
// time to the directory's clock, so differences clear; an address that is
// in a provisioning conflict stays out, as Entra does.
func NewSyncer(dir *ad.FakeClient, tenant *m365.FakeTenant) *dirsync.Fake {
	return NewSyncerWithLatency(dir, tenant, 0)
}

// NewSyncerWithLatency is NewSyncer where a new AD user in the sync scope
// appears in the tenant latency after Sync now instead of at once, as a real
// export takes a while; the console's demo mode uses it so onboarding visibly
// waits for the cloud user. Existing users still update at once.
func NewSyncerWithLatency(dir *ad.FakeClient, tenant *m365.FakeTenant, latency time.Duration) *dirsync.Fake {
	clock := func() time.Time {
		if dir.Now != nil {
			return dir.Now().UTC()
		}
		return time.Now().UTC()
	}
	status, note := dirsync.ClassifyConnectVersion("2.6.92.0", Now)
	f := &dirsync.Fake{K: dirsync.KindConnect, Now: clock, H: dirsync.Health{Server: "srv-entra01.lab.example", Version: "2.6.92.0",
		VersionStatus: status, VersionNote: note, SchedulerEnabled: true, IntervalMinutes: 30, LastCycle: ptr(LastSync),
		NextCycle: ptr(LastSync.Add(30 * time.Minute)), LastResult: "success", AppAuth: ptr(true)}}
	// A real scheduler runs every interval: report the next cycle after the
	// wall clock, so the demo never shows a next cycle in the past.
	f.Adjust = func(h *dirsync.Health) {
		if h.NextCycle == nil || h.IntervalMinutes <= 0 {
			return
		}
		next, now := *h.NextCycle, time.Now().UTC()
		for !next.After(now) {
			next = next.Add(time.Duration(h.IntervalMinutes) * time.Minute)
		}
		h.NextCycle = &next
	}
	var created atomic.Int64
	f.OnSync = func(ctx context.Context, obj ad.Object) error {
		id, err := ad.ImmutableID(obj.First("objectguid"))
		if err != nil {
			return nil // no source anchor: nothing to export
		}
		u, err := tenant.UserByImmutableID(ctx, id)
		if err != nil {
			return err
		}
		mgr := ""
		if dn := obj.First("manager"); dn != "" {
			if m, err := dir.Get(ctx, dn); err == nil {
				mgr = m.First("userprincipalname")
			}
		}
		if u == nil {
			n := int(created.Add(1))
			if latency > 0 {
				time.AfterFunc(latency, func() { _ = export(context.Background(), tenant, obj, id, mgr, clock(), n) })
				return nil
			}
			return export(ctx, tenant, obj, id, mgr, clock(), n)
		}
		copyAttributes(obj, mgr, u)
		for _, e := range u.ProvisioningErrors {
			if strings.EqualFold(e.PropertyName, "ProxyAddresses") {
				u.ProxyAddresses = without(u.ProxyAddresses, e.Value)
			}
		}
		u.OnPremisesLastSyncDateTime = ptr(clock())
		tenant.UpdateUser(*u)
		return nil
	}
	return f
}

// export creates the cloud user for a new AD user in the sync scope, as a
// sync cycle would: immutable ID from objectGUID, the synced attributes, the
// last sync time, and E3 when the user is in the group-based licensing group.
// A cloud-only account already holding the UPN or address would soft match;
// the demo leaves it alone (the onboarding check blocks that case).
func export(ctx context.Context, tenant *m365.FakeTenant, obj ad.Object, id, mgr string, now time.Time, n int) error {
	inScope := false
	for _, ou := range SyncScope() {
		inScope = inScope || ad.UnderDN(obj.DN, ou)
	}
	if !inScope || !hasClass(obj, "user") || hasClass(obj, "computer") {
		return nil
	}
	for _, v := range []string{obj.First("userprincipalname"), obj.First("mail")} {
		if v == "" {
			continue
		}
		if held, err := tenant.UsersByName(ctx, v); err != nil || len(held) > 0 {
			return err
		}
	}
	u := m365.User{ID: cloudID(500 + n), OnPremisesImmutableID: id, OnPremisesSyncEnabled: ptr(true), CreatedDateTime: ptr(now),
		OnPremisesLastSyncDateTime: ptr(now)}
	copyAttributes(obj, mgr, &u)
	var synced []string
	for _, g := range obj.Values("memberof") {
		cn := strings.TrimPrefix(strings.SplitN(g, ",", 2)[0], "CN=")
		if cn == "M365 E3 Licensing" {
			l := e3
			l.ViaGroup = true
			u.Licenses = []m365.License{l}
		}
		synced = append(synced, "g-"+strings.ToLower(strings.ReplaceAll(cn, " ", "-")))
	}
	tenant.UpdateUser(u)
	for _, gid := range synced {
		_ = tenant.AddGroupMember(ctx, gid, u.ID) // synced groups another member already shows
	}
	return nil
}

func without(list []string, v string) []string {
	var out []string
	for _, s := range list {
		if !strings.EqualFold(s, v) {
			out = append(out, s)
		}
	}
	return out
}

func hasClass(o ad.Object, c string) bool {
	for _, v := range o.Values("objectclass") {
		if strings.EqualFold(v, c) {
			return true
		}
	}
	return false
}
