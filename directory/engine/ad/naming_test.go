package ad

import (
	"context"
	"errors"
	"testing"
)

type plainClient struct{ Client }

func TestConfigurationNamingContext(t *testing.T) {
	ctx := context.Background()
	f := NewFake(nil)
	if _, err := ConfigurationNamingContext(ctx, f); !errors.Is(err, errNoConfigNC) {
		t.Fatalf("empty ConfigNC: %v", err)
	}
	f.ConfigNC = "CN=Configuration,DC=example,DC=com"
	nc, err := ConfigurationNamingContext(ctx, f)
	if err != nil || nc != f.ConfigNC {
		t.Fatalf("got %q, %v", nc, err)
	}
	if _, err := ConfigurationNamingContext(ctx, plainClient{f}); err == nil {
		t.Fatal("a client without the rootDSE helper was accepted")
	}
	_ = f.Close()
	if _, err := ConfigurationNamingContext(ctx, f); !errors.Is(err, ErrClosed) {
		t.Fatalf("closed: %v", err)
	}
}

func TestExchangeClasses(t *testing.T) {
	org := Object{DN: "CN=Contoso,CN=Microsoft Exchange,CN=Services,CN=Configuration,DC=example,DC=com",
		Attributes: map[string][]string{"objectclass": {"top", "container", "msExchOrganizationContainer"}}}
	srv := Object{DN: "CN=EX01,CN=Servers,CN=Exchange Administrative Group (FYDIBOHF23SPDLT),CN=Administrative Groups," + org.DN,
		Attributes: map[string][]string{"objectclass": {"top", "server", "msExchExchangeServer"}}}
	for _, tc := range []struct {
		class  Class
		filter string
		match  Object
		other  Object
	}{
		{ClassExchangeOrganization, "(objectClass=msExchOrganizationContainer)", org, srv},
		{ClassExchangeServer, "(objectClass=msExchExchangeServer)", srv, org},
	} {
		f, err := BuildFilter(SearchRequest{Class: tc.class})
		if err != nil || f != tc.filter {
			t.Fatalf("%s: filter %q, %v", tc.class, f, err)
		}
		if !Matches(SearchRequest{Class: tc.class}, tc.match) || Matches(SearchRequest{Class: tc.class}, tc.other) {
			t.Fatalf("%s: Matches disagrees with the filter", tc.class)
		}
	}
}
