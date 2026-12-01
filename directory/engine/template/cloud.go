package template

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Cloud is the Microsoft 365 side of a user template (runbook R9, design
// 8.2a). Every field is optional, so templates written before D4 still load.
type Cloud struct {
	// Licenses are assigned directly to the cloud user. Leave empty when the
	// customer uses group-based licensing through an AD group in Groups.
	Licenses []LicenseSpec `json:"licenses,omitempty"`
	// CloudGroups are cloud-only groups (Entra object IDs) the user joins.
	// Each may be written as the ID alone or as {"id", "name"}; the name is
	// only shown in the preview and the plan.
	CloudGroups []CloudGroup `json:"cloudGroups,omitempty"`
	// UsageLocation is the two-letter country code the cloud user needs
	// before a license can be assigned. When empty, the template's
	// msExchUsageLocation attribute is used (CloudFor).
	UsageLocation string `json:"usageLocation,omitempty"`
	// RemoteRoutingDomain is the tenant's mail routing domain for hybrid
	// mailboxes (for example contoso.mail.onmicrosoft.com).
	RemoteRoutingDomain string `json:"remoteRoutingDomain,omitempty"`
	// OnPremisesOnly marks a template whose users are not synchronized: the
	// cloud steps and the sync scope check are skipped.
	OnPremisesOnly bool `json:"onPremisesOnly,omitempty"`
}

// LicenseSpec is one license by its SKU part number (subscribedSkus
// skuPartNumber, for example SPE_E3), with service plans to turn off by name
// (servicePlanName, for example YAMMER_ENTERPRISE).
type LicenseSpec struct {
	SkuPartNumber string   `json:"skuPartNumber"`
	DisabledPlans []string `json:"disabledPlans,omitempty"`
}

// CloudGroup is a cloud group by Entra object ID, with an optional name for
// display.
type CloudGroup struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// UnmarshalJSON accepts "guid" or {"id": "guid", "name": "..."}; unknown
// fields are refused as elsewhere in a template.
func (g *CloudGroup) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var id string
		if err := json.Unmarshal(b, &id); err != nil {
			return err
		}
		*g = CloudGroup{ID: id}
		return nil
	}
	type plain CloudGroup
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var p plain
	if err := dec.Decode(&p); err != nil {
		return err
	}
	*g = CloudGroup(p)
	return nil
}

// Label is the group's name, or its ID when it has none.
func (g CloudGroup) Label() string {
	if strings.TrimSpace(g.Name) != "" {
		return g.Name
	}
	return g.ID
}

// Validate checks the cloud section's shape.
func (c Cloud) Validate() error {
	if c.OnPremisesOnly && (len(c.Licenses) > 0 || len(c.CloudGroups) > 0 || c.RemoteRoutingDomain != "") {
		return errors.New("an on-premises only template cannot have licenses, cloud groups or a remote routing domain")
	}
	seen := map[string]bool{}
	for _, l := range c.Licenses {
		p := strings.ToUpper(strings.TrimSpace(l.SkuPartNumber))
		if p == "" || !partNumber(p) {
			return fmt.Errorf("license %q is not a SKU part number (for example SPE_E3)", l.SkuPartNumber)
		}
		if seen[p] {
			return fmt.Errorf("license %s is listed twice", p)
		}
		seen[p] = true
		for _, d := range l.DisabledPlans {
			if !partNumber(strings.ToUpper(strings.TrimSpace(d))) {
				return fmt.Errorf("license %s: %q is not a service plan name", p, d)
			}
		}
	}
	seen = map[string]bool{}
	for _, g := range c.CloudGroups {
		id := strings.ToLower(strings.TrimSpace(g.ID))
		if !IsGUID(id) {
			return fmt.Errorf("cloud group %q is not an object ID (a GUID)", g.ID)
		}
		if seen[id] {
			return fmt.Errorf("cloud group %s is listed twice", g.ID)
		}
		seen[id] = true
	}
	if c.UsageLocation != "" && !CountryCode(c.UsageLocation) {
		return fmt.Errorf("usage location %q is not a two-letter country code", c.UsageLocation)
	}
	if d := c.RemoteRoutingDomain; d != "" && !domainName(d) {
		return fmt.Errorf("remote routing domain %q is not a domain name (for example contoso.mail.onmicrosoft.com)", d)
	}
	return nil
}

// CloudFor returns the template's cloud section for a preview, with the
// usage location taken from msExchUsageLocation when the template names
// none. Nil when the template has no cloud section and no usage location.
func (t Template) CloudFor(p Preview) *Cloud {
	var c Cloud
	if t.Cloud != nil {
		c = *t.Cloud
		c.Licenses = append([]LicenseSpec(nil), c.Licenses...)
		c.CloudGroups = append([]CloudGroup(nil), c.CloudGroups...)
	}
	if c.UsageLocation == "" {
		for _, a := range p.Attributes {
			if strings.EqualFold(a.Name, "msExchUsageLocation") && len(a.Values) > 0 {
				c.UsageLocation = a.Values[0]
			}
		}
	}
	c.UsageLocation = strings.ToUpper(strings.TrimSpace(c.UsageLocation))
	if t.Cloud == nil && c.UsageLocation == "" {
		return nil
	}
	return &c
}

// IsGUID reports whether s has the 8-4-4-4-12 hexadecimal shape.
func IsGUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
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

// CountryCode reports whether s is two ASCII letters.
func CountryCode(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) == 2 && letter(s[0]) && letter(s[1])
}

func letter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

func partNumber(s string) bool {
	if s == "" || len(s) > 100 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(letter(c) || '0' <= c && c <= '9' || c == '_' || c == '-' || c == '.') {
			return false
		}
	}
	return true
}

func domainName(s string) bool {
	if len(s) > 253 || !strings.Contains(s, ".") {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(letter(c) || '0' <= c && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}
