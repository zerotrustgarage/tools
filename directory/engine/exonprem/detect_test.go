package exonprem

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/zerotrustgarage/tools/directory/engine/ad"
)

const testConfigNC = "CN=Configuration,DC=example,DC=com"

func obj(dn string, classes ...string) ad.Object {
	return ad.Object{DN: dn, Attributes: map[string][]string{"objectclass": classes, "cn": {strings.TrimPrefix(ad.RDN(dn), "CN=")}}}
}

var (
	servicesObj = obj("CN=Services,"+testConfigNC, "top", "container")
	exchObj     = obj("CN=Microsoft Exchange,CN=Services,"+testConfigNC, "top", "msExchConfigurationContainer")
	orgObj      = obj("CN=Contoso,CN=Microsoft Exchange,CN=Services,"+testConfigNC, "top", "container", "msExchOrganizationContainer")
	agObj       = obj("CN=Exchange Administrative Group (FYDIBOHF23SPDLT),CN=Administrative Groups,"+orgObj.DN, "top", "msExchAdminGroup")
	ex01        = obj("CN=EX01,CN=Servers,"+agObj.DN, "top", "server", "msExchExchangeServer")
	ex02        = obj("CN=EX02,CN=Servers,"+agObj.DN, "top", "server", "msExchExchangeServer")
	userObj     = obj("CN=Alex,OU=Staff,DC=example,DC=com", "top", "person", "organizationalPerson", "user")
)

func fakeConfig(objects ...ad.Object) *ad.FakeClient {
	f := ad.NewFake(append([]ad.Object{servicesObj, userObj}, objects...))
	f.ConfigNC = testConfigNC
	return f
}

func TestDetectModels(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		objects []ad.Object
		model   Model
		org     string
		servers []string
	}{
		{"cloud-only, AD never prepared", nil, ModelCloudOnly, "", nil},
		{"cloud-only, container without organization", []ad.Object{exchObj}, ModelCloudOnly, "", nil},
		{"hybrid-server", []ad.Object{exchObj, orgObj, agObj, ex01, ex02}, ModelHybridServer, "Contoso", []string{"EX01", "EX02"}},
		{"hybrid-tools", []ad.Object{exchObj, orgObj, agObj}, ModelHybridTools, "Contoso", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fakeConfig(tc.objects...)
			nc, err := ad.ConfigurationNamingContext(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			d, err := Detect(ctx, f, nc)
			if err != nil {
				t.Fatal(err)
			}
			if d.Model != tc.model || d.Organization != tc.org || strings.Join(d.Servers, ",") != strings.Join(tc.servers, ",") || d.Note == "" {
				t.Fatalf("detection %+v", d)
			}
			if tc.model == ModelHybridTools && !strings.Contains(d.Note, "CU12") {
				t.Fatalf("tools note %q", d.Note)
			}
			if tc.model == ModelHybridServer && !strings.Contains(d.Note, "hybrid-tools") {
				t.Fatalf("server note %q", d.Note)
			}
		})
	}
}

func TestDetectSearchesOnlyTheExchangeContainer(t *testing.T) {
	f := fakeConfig(exchObj, orgObj, agObj, ex01)
	var reqs []ad.SearchRequest
	f.SearchFunc = func(req ad.SearchRequest, all []ad.Object) ([]ad.Object, error) {
		reqs = append(reqs, req)
		var out []ad.Object
		for _, o := range all {
			if ad.Matches(req, o) {
				out = append(out, o)
			}
		}
		return out, nil
	}
	if _, err := Detect(context.Background(), f, testConfigNC); err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 2 || reqs[0].Class != ad.ClassExchangeOrganization || !reqs[0].OneLevel ||
		reqs[0].Under != "CN=Microsoft Exchange,CN=Services,"+testConfigNC ||
		reqs[1].Class != ad.ClassExchangeServer || reqs[1].Under != orgObj.DN || reqs[0].Query != "" || reqs[1].Query != "" {
		t.Fatalf("requests %+v", reqs)
	}
}

func TestDetectErrors(t *testing.T) {
	ctx := context.Background()
	// A missing Exchange container (the native client's noSuchObject) is model A.
	f := fakeConfig()
	f.SearchFunc = func(ad.SearchRequest, []ad.Object) ([]ad.Object, error) { return nil, ad.ErrNotFound }
	if d, err := Detect(ctx, f, testConfigNC); err != nil || d.Model != ModelCloudOnly {
		t.Fatalf("not found: %+v %v", d, err)
	}
	boom := errors.New("ldap down")
	f.SearchFunc = func(ad.SearchRequest, []ad.Object) ([]ad.Object, error) { return nil, boom }
	if _, err := Detect(ctx, f, testConfigNC); !errors.Is(err, boom) {
		t.Fatalf("search error: %v", err)
	}
	second := obj("CN=Fabrikam,CN=Microsoft Exchange,CN=Services,"+testConfigNC, "msExchOrganizationContainer")
	if _, err := Detect(ctx, fakeConfig(exchObj, orgObj, second), testConfigNC); err == nil {
		t.Fatal("two organizations accepted")
	}
	for _, nc := range []string{"", "  ", "configuration", "CN=Configuration\n,DC=x"} {
		if _, err := Detect(ctx, fakeConfig(), nc); err == nil {
			t.Fatalf("naming context %q accepted", nc)
		}
	}
	if _, err := Detect(ctx, nil, testConfigNC); err == nil {
		t.Fatal("nil client accepted")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Detect(cctx, fakeConfig(exchObj, orgObj), testConfigNC); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}
