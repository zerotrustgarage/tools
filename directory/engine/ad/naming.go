package ad

import (
	"context"
	"errors"
)

var errNoConfigNC = errors.New("the rootDSE has no configurationNamingContext")

// configNamer is implemented by the Windows client and FakeClient.
type configNamer interface {
	configurationNamingContext(context.Context) (string, error)
}

// ConfigurationNamingContext reads the forest's configuration naming context
// (for example "CN=Configuration,DC=example,DC=com") from the rootDSE of the
// DC that c is bound to. Searching that partition needs a second client
// opened with Config.BaseDN set to it, since SearchRequest.Under must lie
// within the configured base.
func ConfigurationNamingContext(ctx context.Context, c Client) (string, error) {
	n, ok := c.(configNamer)
	if !ok {
		return "", errors.New("this directory client cannot read the configuration naming context")
	}
	return n.configurationNamingContext(ctx)
}
