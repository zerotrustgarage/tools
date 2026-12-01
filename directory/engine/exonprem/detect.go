package exonprem

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/zerotrustgarage/tools/directory/engine/ad"
)

// maxServers bounds the Exchange server objects Detect reads.
const maxServers = 200

// ExchangeContainerDN is the Microsoft Exchange container of the
// configuration partition, where the Exchange organization lives (MS-ADTS
// configuration naming context; Exchange creates it in /PrepareAD).
func ExchangeContainerDN(configNC string) string {
	return "CN=Microsoft Exchange,CN=Services," + strings.TrimSpace(configNC)
}

// Detect finds the customer's mailbox model (runbook 4.3) in the AD
// configuration partition: no Exchange organization (msExchOrganizationContainer)
// under CN=Microsoft Exchange,CN=Services is model A (cloud-only); an
// organization with Exchange server objects (msExchExchangeServer) is model B
// (hybrid-server); an organization without servers is model C
// (hybrid-tools).
//
// c must be a client whose search base contains configNC, for example one
// opened with Config.BaseDN set to the value ad.ConfigurationNamingContext
// returns, because SearchRequest.Under must lie within the client's base.
// Only names and object classes are used; the search requests the client's
// usual non-secret attributes.
func Detect(ctx context.Context, c ad.Client, configNC string) (Detection, error) {
	if c == nil {
		return Detection{}, errors.New("no directory client for the configuration partition")
	}
	configNC = strings.TrimSpace(configNC)
	if configNC == "" || !strings.Contains(configNC, "=") || strings.ContainsAny(configNC, "\x00\r\n") {
		return Detection{}, fmt.Errorf("%q is not a configuration naming context", configNC)
	}
	exch := ExchangeContainerDN(configNC)

	orgs, err := c.Search(ctx, ad.SearchRequest{Class: ad.ClassExchangeOrganization, Under: exch, OneLevel: true, Limit: 10})
	if errors.Is(err, ad.ErrNotFound) {
		// No Microsoft Exchange container: AD was never prepared for Exchange.
		return cloudOnly(), nil
	}
	if err != nil {
		return Detection{}, fmt.Errorf("search for the Exchange organization: %w", err)
	}
	if len(orgs.Objects) == 0 {
		return cloudOnly(), nil
	}
	if len(orgs.Objects) > 1 {
		return Detection{}, fmt.Errorf("found %d Exchange organizations under %s; an AD forest holds one", len(orgs.Objects), exch)
	}
	org := orgs.Objects[0]
	d := Detection{Organization: objectName(org)}

	servers, err := c.Search(ctx, ad.SearchRequest{Class: ad.ClassExchangeServer, Under: org.DN, Limit: maxServers})
	if err != nil && !errors.Is(err, ad.ErrNotFound) {
		return Detection{}, fmt.Errorf("search for Exchange servers: %w", err)
	}
	for _, s := range servers.Objects {
		if n := objectName(s); n != "" {
			d.Servers = append(d.Servers, n)
		}
	}
	if len(servers.Objects) > 0 {
		d.Model = ModelHybridServer
		d.Note = fmt.Sprintf("Exchange organization %q with %d server object(s) in AD: mailboxes are created with Enable-RemoteMailbox through remote PowerShell on an Exchange server. "+
			"Microsoft says not to uninstall the last server when moving to the management tools, so a server that was shut down permanently keeps its object here; "+
			"if every listed server is shut down, set the model to hybrid-tools in the settings.", d.Organization, len(servers.Objects))
		if servers.Truncated {
			d.Note += fmt.Sprintf(" Only the first %d servers are listed.", maxServers)
		}
		return d, nil
	}
	d.Model = ModelHybridTools
	d.Note = fmt.Sprintf("Exchange organization %q with no Exchange servers: mailboxes are created with Enable-RemoteMailbox through the Exchange Server 2019 CU12 or later management tools "+
		"(Recipient Management snap-in) on the configured tools host, as a member of the Recipient Management EMT group or a domain admin. "+
		"Check that the tools are installed there; this cannot be seen in AD.", d.Organization)
	return d, nil
}

func cloudOnly() Detection {
	return Detection{Model: ModelCloudOnly, Note: "No Exchange organization in AD: Exchange Online manages mailboxes, and the license creates the mailbox."}
}

// objectName is the object's cn, or the value of its RDN.
func objectName(o ad.Object) string {
	if n := strings.TrimSpace(o.First("cn")); n != "" {
		return clean(n, 256)
	}
	r := ad.RDN(o.DN)
	if i := strings.IndexByte(r, '='); i >= 0 {
		r = r[i+1:]
	}
	return clean(r, 256)
}
