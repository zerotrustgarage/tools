// Package onboarding is the starter workflow (design 8.2, 8.2a; runbook 3.2):
// hybrid-ready checks (R10, R12, R13), the whole job as one plan before
// anything runs, and the job itself on engine/workflow: the AD account through
// the plan and apply engines, the remote mailbox through the on-premises
// Exchange tools, Sync now, the wait for the cloud user, usage location,
// licenses and cloud groups through Microsoft Graph, a read-back, and the
// starter sheet for the manager (R14). Every step runs as the signed-in
// technician: AD and Exchange as the AD account, cloud steps through the
// technician's delegated Microsoft 365 session. Directory and tenant values
// are untrusted; they reach the console as text only.
package onboarding

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zerotrustgarage/tools/directory/engine/ad"
	"github.com/zerotrustgarage/tools/directory/engine/dirsync"
	"github.com/zerotrustgarage/tools/directory/engine/exonprem"
	"github.com/zerotrustgarage/tools/directory/engine/m365"
	"github.com/zerotrustgarage/tools/directory/engine/mirror"
	"github.com/zerotrustgarage/tools/directory/engine/plan"
	"github.com/zerotrustgarage/tools/directory/engine/template"
	"github.com/zerotrustgarage/tools/directory/engine/workflow"
)

// Kind is the workflow job kind.
const Kind = "onboarding"

// Default timings (design 8.2a).
const (
	DefaultPoll       = 15 * time.Second
	DefaultWait       = 10 * time.Minute
	DefaultVerifyWait = 2 * time.Minute
)

// SyncScope lists the OUs whose objects are synchronized to Microsoft 365
// (subtrees). For now it comes from the settings; a reader of the Connect
// Sync configuration may implement it later.
type SyncScope interface {
	OUs(ctx context.Context) ([]string, error)
}

// ScopeList is a SyncScope from a list of OU DNs.
type ScopeList []string

func (s ScopeList) OUs(context.Context) ([]string, error) { return append([]string(nil), s...), nil }

// Deps are the signed-in technician's connections. A nil connection has its
// reason in the matching note, which the checks show as written.
type Deps struct {
	AD          ad.Writer
	Cloud       m365.Writer
	CloudNote   string
	Syncer      dirsync.Syncer
	SyncNote    string
	Mailbox     exonprem.Mailboxer
	MailboxNote string
	Scope       SyncScope // nil: not configured
	Now         func() time.Time
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

// Status of one check.
type Status string

const (
	StatusOK    Status = "ok"
	StatusWarn  Status = "warn"
	StatusBlock Status = "block"
)

// Check is one hybrid-ready check (runbook R12) in plain language.
type Check struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Status  Status `json:"status"`
	Message string `json:"message"`
}

// CheckReport is the outcome of Checks. Blocked is true when any check
// blocks; the plan cannot run then.
type CheckReport struct {
	Template        string           `json:"template"`
	TemplateVersion int              `json:"templateVersion"`
	Preview         template.Preview `json:"preview"`
	Checks          []Check          `json:"checks"`
	Blocked         bool             `json:"blocked"`
	Warnings        int              `json:"warnings"`
}

func (r *CheckReport) add(id, label string, s Status, msg string) {
	r.Checks = append(r.Checks, Check{ID: id, Label: label, Status: s, Message: msg})
	switch s {
	case StatusBlock:
		r.Blocked = true
	case StatusWarn:
		r.Warnings++
	}
}

// LicensePlan is one license resolved against the tenant's subscriptions.
type LicensePlan struct {
	SkuID           string   `json:"skuId"`
	SkuPartNumber   string   `json:"skuPartNumber"`
	DisabledPlans   []string `json:"disabledPlans,omitempty"`   // service plan names
	DisabledPlanIDs []string `json:"disabledPlanIds,omitempty"` // their IDs, as assignLicense takes them
	Available       int      `json:"available"`
}

// Label names the license for people.
func (l LicensePlan) Label() string {
	if len(l.DisabledPlans) == 0 {
		return l.SkuPartNumber
	}
	return l.SkuPartNumber + " (without " + strings.Join(l.DisabledPlans, ", ") + ")"
}

// GroupPlan is one cloud group the starter joins.
type GroupPlan struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// resolved is what the checks found that the plan needs.
type resolved struct {
	licenses []LicensePlan
	groups   []GroupPlan
	model    exonprem.Model
	rra      string
	manager  string // display name
}

// Checks runs the hybrid-ready checks for a filled form (runbook R10, R12,
// R13). Nothing is written.
func Checks(ctx context.Context, d Deps, t template.Template, form template.Form) (CheckReport, error) {
	r, _, err := checks(ctx, d, t, form)
	return r, err
}

func checks(ctx context.Context, d Deps, t template.Template, form template.Form) (CheckReport, resolved, error) {
	r := CheckReport{Template: t.Name, TemplateVersion: t.Version, Checks: []Check{}}
	var res resolved
	if t.Class != "" && !strings.EqualFold(t.Class, "user") {
		return r, res, errors.New("onboarding needs a user template")
	}
	if d.AD == nil {
		return r, res, errors.New("sign in first")
	}
	p, err := template.Build(ctx, d.AD, t, form)
	if err != nil {
		return r, res, err
	}
	r.Preview = p
	if len(p.Problems) > 0 {
		r.add("form", "Form", StatusBlock, strings.Join(p.Problems, "; ")+".")
		return r, res, nil
	}
	names := fmt.Sprintf("%s, %s and %s are free in Active Directory.", p.SAMAccountName, p.UserPrincipalName, firstNonEmpty(p.Mail, "no email address"))
	if len(p.Notes) > 0 {
		r.add("names", "Names", StatusWarn, strings.Join(p.Notes, "; ")+". "+names)
	} else {
		r.add("names", "Names", StatusOK, names)
	}
	cloud := p.Cloud
	if cloud == nil {
		cloud = &template.Cloud{}
	}
	onPrem := cloud.OnPremisesOnly

	// Sync scope.
	ou := ad.ParentDN(p.DN)
	switch {
	case onPrem:
		r.add("scope", "Sync scope", StatusOK, "The template is on-premises only: the user is not synchronized and the cloud steps are skipped.")
	case d.Scope == nil:
		r.add("scope", "Sync scope", StatusWarn, "The sync scope is not configured in the settings, so "+ou+" could not be checked. A user outside the scope never reaches Microsoft 365, and the job would wait for it.")
	default:
		ous, err := d.Scope.OUs(ctx)
		if err != nil {
			return r, res, fmt.Errorf("read the sync scope: %w", err)
		}
		in := false
		for _, s := range ous {
			in = in || ad.UnderDN(ou, s)
		}
		if in {
			r.add("scope", "Sync scope", StatusOK, ou+" is inside the sync scope.")
		} else {
			r.add("scope", "Sync scope", StatusBlock, ou+" is outside the sync scope, so the user would never reach Microsoft 365. Choose a template whose OU is synchronized, or mark the template on-premises only.")
		}
	}

	// Manager (R13).
	mgrDN := attr(p, "manager")
	var mgr ad.Object
	if mgrDN != "" {
		var err error
		if mgr, err = d.AD.Get(ctx, mgrDN); err != nil {
			r.add("manager", "Manager", StatusBlock, "The manager was not found in Active Directory.")
		} else {
			res.manager = firstNonEmpty(mgr.First("displayname"), ad.RDN(mgrDN))
		}
	}

	if !onPrem && d.Cloud == nil {
		r.add("microsoft365", "Microsoft 365", StatusBlock, firstNonEmpty(d.CloudNote, "Sign in to Microsoft 365 with onboarding switched on: the cloud steps run as your Microsoft 365 account."))
	}
	if mgrDN != "" && mgr.DN != "" {
		switch {
		case onPrem || d.Cloud == nil:
			r.add("manager", "Manager", StatusOK, res.manager+".")
		default:
			u, err := mirror.Find(ctx, d.Cloud, mgr)
			switch {
			case err != nil:
				r.add("manager", "Manager", StatusWarn, res.manager+": the manager's cloud account could not be read: "+err.Error())
			case u == nil:
				r.add("manager", "Manager", StatusWarn, res.manager+" has no linked cloud account, so the starter's manager stays empty in Microsoft 365 after sync.")
			default:
				r.add("manager", "Manager", StatusOK, res.manager+", linked in Microsoft 365 as "+u.UserPrincipalName+": the cloud manager is set by sync.")
			}
		}
	} else if mgrDN == "" {
		r.add("manager", "Manager", StatusOK, "No manager was given; the starter sheet goes to whoever the ticket names.")
	}

	if !onPrem && d.Cloud != nil {
		if err := cloudChecks(ctx, d, p, cloud, &r, &res); err != nil {
			return r, res, err
		}
	}
	if !onPrem {
		mailboxCheck(d, p, cloud, &r, &res)
		if d.Syncer == nil {
			r.add("sync", "Directory sync", StatusWarn, firstNonEmpty(d.SyncNote, "No sync method is configured")+". The job cannot start a sync; it waits for the next scheduled cycle, and Continue checks again if that takes longer than the wait.")
		} else if d.Syncer.Kind() == dirsync.KindCloud {
			r.add("sync", "Directory sync", StatusOK, "Sync now provisions the user on demand with Cloud Sync.")
		} else {
			r.add("sync", "Directory sync", StatusOK, "Sync now starts a Connect Sync delta cycle.")
		}
	}
	return r, res, nil
}

func cloudChecks(ctx context.Context, d Deps, p template.Preview, cloud *template.Cloud, r *CheckReport, res *resolved) error {
	org, err := d.Cloud.Organization(ctx)
	if err != nil {
		return fmt.Errorf("read the tenant's domains: %w", err)
	}
	verified := map[string]bool{}
	for _, v := range org.VerifiedDomains {
		verified[strings.ToLower(v)] = true
	}
	var bad []string
	for _, a := range []string{p.UserPrincipalName, p.Mail} {
		if dom := domainOf(a); dom != "" && !verified[dom] {
			bad = append(bad, dom)
		}
	}
	if len(bad) > 0 {
		r.add("domains", "Domains", StatusBlock, strings.Join(unique(bad), ", ")+" is not a verified domain in the tenant: the cloud account would get an onmicrosoft.com name. Verify the domain in Microsoft 365 or change the template.")
	} else {
		r.add("domains", "Domains", StatusOK, "The sign-in and email domains are verified in the tenant.")
	}

	// Soft match: a cloud-only account already holding the UPN or an address.
	addrs := []string{p.UserPrincipalName, p.Mail}
	for _, v := range attrValues(p, "proxyAddresses") {
		if i := strings.IndexByte(v, ':'); i > 0 && strings.EqualFold(v[:i], "smtp") {
			addrs = append(addrs, v[i+1:])
		}
	}
	held := false
	for _, a := range unique(addrs) {
		if a == "" {
			continue
		}
		users, err := d.Cloud.UsersByName(ctx, a)
		if err != nil {
			return fmt.Errorf("look for cloud accounts holding %s: %w", a, err)
		}
		for _, u := range users {
			held = true
			if u.OnPremisesSyncEnabled == nil || !*u.OnPremisesSyncEnabled {
				r.add("soft-match", "Existing cloud account", StatusBlock, fmt.Sprintf("The cloud-only account %s already holds %s. On the next sync the new AD user would soft match it and take it over. Remove or rename that account first, or confirm with the customer that it should be joined and do it by hand.", u.UserPrincipalName, a))
			} else {
				r.add("soft-match", "Existing cloud account", StatusBlock, fmt.Sprintf("%s is already used by the synced account %s (another AD object). Sync would report a duplicate attribute error.", a, u.UserPrincipalName))
			}
		}
	}
	if !held {
		r.add("soft-match", "Existing cloud account", StatusOK, "No cloud account holds the sign-in name or the email addresses.")
	}

	// Licenses.
	if len(cloud.Licenses) == 0 {
		msg := "The template assigns no licenses directly."
		if g := licensingGroups(p.Groups); len(g) > 0 {
			msg += " Licensing comes from the AD group " + strings.Join(g, ", ") + " (group-based licensing)."
		}
		r.add("licenses", "Licenses", StatusOK, msg)
	} else {
		skus, err := d.Cloud.SubscribedSkus(ctx)
		if err != nil {
			return fmt.Errorf("read the tenant's licenses: %w", err)
		}
		for _, l := range cloud.Licenses {
			lp, msg, ok := resolveLicense(skus, l)
			if !ok {
				r.add("licenses", "Licenses", StatusBlock, msg)
				continue
			}
			res.licenses = append(res.licenses, lp)
			r.add("licenses", "Licenses", StatusOK, msg)
		}
	}

	// Usage location.
	switch loc := cloud.UsageLocation; {
	case loc != "" && !template.CountryCode(loc):
		r.add("usage-location", "Usage location", StatusBlock, loc+" is not a two-letter country code.")
	case loc != "":
		r.add("usage-location", "Usage location", StatusOK, loc+": set on the cloud user if sync does not bring it.")
	case len(cloud.Licenses) > 0:
		r.add("usage-location", "Usage location", StatusBlock, "No usage location: Microsoft 365 refuses a license without one. Set usageLocation in the template's cloud section or the msExchUsageLocation attribute.")
	default:
		r.add("usage-location", "Usage location", StatusWarn, "No usage location: group-based licensing then uses the tenant's country.")
	}

	// Cloud groups.
	for _, g := range cloud.CloudGroups {
		cg, err := d.Cloud.GroupByID(ctx, g.ID)
		if err != nil {
			return fmt.Errorf("read cloud group %s: %w", g.ID, err)
		}
		switch {
		case cg == nil:
			r.add("cloud-groups", "Cloud groups", StatusBlock, "The cloud group "+g.Label()+" was not found in the tenant.")
		case cg.OnPremisesSyncEnabled || cg.Kind == "synced":
			r.add("cloud-groups", "Cloud groups", StatusBlock, cg.DisplayName+" is synchronized from AD: its members change in AD. Add the AD group to the template's groups instead.")
		case cg.Kind == "role":
			r.add("cloud-groups", "Cloud groups", StatusBlock, cg.DisplayName+" is role-assignable: its members get an Entra role, which is Tier 0 and outside every workflow.")
		default:
			res.groups = append(res.groups, GroupPlan{ID: cg.ID, Name: firstNonEmpty(cg.DisplayName, g.Label())})
			r.add("cloud-groups", "Cloud groups", StatusOK, cg.DisplayName+" will be added.")
		}
	}
	return nil
}

func resolveLicense(skus []m365.Sku, l template.LicenseSpec) (LicensePlan, string, bool) {
	part := strings.ToUpper(strings.TrimSpace(l.SkuPartNumber))
	for _, s := range skus {
		if !strings.EqualFold(s.PartNumber, part) {
			continue
		}
		lp := LicensePlan{SkuID: s.ID, SkuPartNumber: s.PartNumber, Available: s.Available()}
		for _, name := range l.DisabledPlans {
			found := false
			for _, pl := range s.Plans {
				if strings.EqualFold(pl.Name, name) {
					lp.DisabledPlans = append(lp.DisabledPlans, pl.Name)
					lp.DisabledPlanIDs = append(lp.DisabledPlanIDs, pl.ID)
					found = true
				}
			}
			if !found {
				return lp, fmt.Sprintf("%s has no service plan named %s.", s.PartNumber, name), false
			}
		}
		if s.Available() < 1 {
			return lp, fmt.Sprintf("No %s licenses are free (%d of %d assigned). Free one or buy more before onboarding.", s.PartNumber, s.Consumed, s.Enabled), false
		}
		return lp, fmt.Sprintf("%s: %d of %d free.", lp.Label(), s.Available(), s.Enabled), true
	}
	return LicensePlan{SkuPartNumber: part}, "The tenant has no " + part + " subscription.", false
}

func mailboxCheck(d Deps, p template.Preview, cloud *template.Cloud, r *CheckReport, res *resolved) {
	if d.Mailbox == nil {
		note := firstNonEmpty(d.MailboxNote, "Exchange step not configured")
		if cloud.RemoteRoutingDomain != "" {
			r.add("mailbox", "Mailbox", StatusBlock, "The template has a remote routing domain for hybrid Exchange, but the mailbox step cannot run: "+note+". Configure the Exchange step first.")
			return
		}
		r.add("mailbox", "Mailbox", StatusWarn, note+". A customer without on-premises Exchange needs nothing: the license creates the mailbox. With hybrid Exchange, configure the Exchange step first.")
		return
	}
	det := d.Mailbox.Detection()
	res.model = det.Model
	switch det.Model {
	case exonprem.ModelCloudOnly:
		r.add("mailbox", "Mailbox", StatusOK, "Exchange Online only (model A): the license creates the mailbox.")
	case exonprem.ModelHybridServer, exonprem.ModelHybridTools:
		name := "hybrid with an Exchange server (model B)"
		if det.Model == exonprem.ModelHybridTools {
			name = "hybrid with the Exchange management tools (model C)"
		}
		if cloud.RemoteRoutingDomain == "" {
			r.add("mailbox", "Mailbox", StatusBlock, "This customer is "+name+", so the mailbox is created with Enable-RemoteMailbox, which needs the template's remote routing domain (for example contoso.mail.onmicrosoft.com).")
			return
		}
		res.rra = localPart(firstNonEmpty(p.Mail, p.UserPrincipalName)) + "@" + strings.ToLower(cloud.RemoteRoutingDomain)
		if err := exonprem.ValidateRemoteRoutingAddress(res.rra); err != nil {
			r.add("mailbox", "Mailbox", StatusBlock, "The remote routing address "+res.rra+" is not valid: "+err.Error())
			return
		}
		r.add("mailbox", "Mailbox", StatusOK, "This customer is "+name+": Enable-RemoteMailbox with the remote routing address "+res.rra+".")
	default:
		r.add("mailbox", "Mailbox", StatusBlock, "The mailbox model could not be detected: "+firstNonEmpty(det.Note, "no detail")+". Set it in the settings.")
	}
}

// PlanStep is one step of the job as the plan shows it: what runs, where and
// as whom.
type PlanStep struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	System   string   `json:"system"`
	Identity string   `json:"identity"`
	Target   string   `json:"target,omitempty"`
	Actions  []string `json:"actions"`
	// Skip is true when the step has nothing to do for this template; it
	// still appears in the job and the record as skipped.
	Skip bool `json:"skip,omitempty"`
}

// OnboardingPlan is the whole job, computed before anything runs (design
// 8.2a). Hash covers every step.
type OnboardingPlan struct {
	ID                   string           `json:"id"`
	Created              time.Time        `json:"created"`
	Title                string           `json:"title"`
	Template             string           `json:"template"`
	TemplateVersion      int              `json:"templateVersion"`
	Ticket               string           `json:"ticket,omitempty"`
	Technician           string           `json:"technician"`
	CloudAccount         string           `json:"cloudAccount,omitempty"`
	DC                   string           `json:"dc"`
	Preview              template.Preview `json:"preview"`
	Checks               CheckReport      `json:"checks"`
	AD                   plan.Plan        `json:"ad"`
	Steps                []PlanStep       `json:"steps"`
	OnPremisesOnly       bool             `json:"onPremisesOnly"`
	UsageLocation        string           `json:"usageLocation,omitempty"`
	Licenses             []LicensePlan    `json:"licenses,omitempty"`
	CloudGroups          []GroupPlan      `json:"cloudGroups,omitempty"`
	MailboxModel         exonprem.Model   `json:"mailboxModel,omitempty"`
	RemoteRoutingAddress string           `json:"remoteRoutingAddress,omitempty"`
	SyncKind             dirsync.Kind     `json:"syncKind,omitempty"`
	Manager              string           `json:"manager,omitempty"`
	MustChange           bool             `json:"mustChange"`
	Enable               bool             `json:"enable"`
	Blocked              bool             `json:"blocked"`
	Tier0                bool             `json:"tier0"`
	Hash                 string           `json:"hash"`
}

// ComputeHash is the hash of the plan's content: the AD plan's hash and
// every other step, so the record shows that what ran is what was reviewed.
func (p OnboardingPlan) ComputeHash() string {
	c := struct {
		Template        string
		Version         int
		Ticket          string
		Technician      string
		CloudAccount    string
		AD              string
		Steps           []PlanStep
		OnPremisesOnly  bool
		UsageLocation   string
		Licenses        []LicensePlan
		Groups          []GroupPlan
		Model           exonprem.Model
		RemoteRouting   string
		SyncKind        dirsync.Kind
		Checks          []Check
		DN, UPN, Mail   string
		Enable, MustChg bool
	}{p.Template, p.TemplateVersion, p.Ticket, p.Technician, p.CloudAccount, p.AD.Hash(), p.Steps, p.OnPremisesOnly, p.UsageLocation,
		p.Licenses, p.CloudGroups, p.MailboxModel, p.RemoteRoutingAddress, p.SyncKind, p.Checks.Checks, p.Preview.DN,
		p.Preview.UserPrincipalName, p.Preview.Mail, p.Enable, p.MustChange}
	b, _ := json.Marshal(c)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// Options set the job's timings; zero values use the defaults.
type Options struct {
	Poll       time.Duration // between checks for the cloud user (15 s)
	Wait       time.Duration // how long to wait for it (10 min)
	VerifyWait time.Duration // how long the read-back waits for Graph to show the changes (2 min)
}

func (o Options) withDefaults() Options {
	if o.Poll <= 0 {
		o.Poll = DefaultPoll
	}
	if o.Wait <= 0 {
		o.Wait = DefaultWait
	}
	if o.VerifyWait <= 0 {
		o.VerifyWait = DefaultVerifyWait
	}
	return o
}

// Plan runs the checks and builds the whole job (design 8.2a). A form with
// problems returns the report in the plan and an error; blocking checks or
// AD warnings return a plan with Blocked set, which Run refuses.
func Plan(ctx context.Context, d Deps, t template.Template, form template.Form, ticket string, o Options) (OnboardingPlan, error) {
	o = o.withDefaults()
	report, res, err := checks(ctx, d, t, form)
	p := OnboardingPlan{ID: newID(), Created: d.now(), Template: t.Name, TemplateVersion: t.Version, Ticket: strings.TrimSpace(ticket), Checks: report,
		Preview: report.Preview}
	if err != nil {
		return p, err
	}
	if len(report.Preview.Problems) > 0 {
		return p, errors.New(strings.Join(report.Preview.Problems, "; "))
	}
	adPlan, prev, err := template.Plan(ctx, d.AD, t, form, ticket, plan.Options{Now: d.Now})
	if err != nil {
		return p, err
	}
	adPlan.ID = p.ID // the AD changes are recorded under the job
	p.AD, p.Preview, p.Technician, p.DC = adPlan, prev, adPlan.Technician, adPlan.DC
	p.Title = "Onboarding " + firstNonEmpty(prev.DisplayName, prev.CN) + " (" + t.Name + ")"
	for _, c := range adPlan.Changes {
		if c.Kind == plan.KindCreate {
			p.Enable, p.MustChange = c.Enable, c.MustChange
		}
	}
	cloud := prev.Cloud
	if cloud == nil {
		cloud = &template.Cloud{}
	}
	p.OnPremisesOnly, p.UsageLocation = cloud.OnPremisesOnly, cloud.UsageLocation
	p.Licenses, p.CloudGroups, p.MailboxModel, p.RemoteRoutingAddress, p.Manager = res.licenses, res.groups, res.model, res.rra, res.manager
	if d.Cloud != nil {
		p.CloudAccount = d.Cloud.Account()
	}
	if d.Syncer != nil && !p.OnPremisesOnly {
		p.SyncKind = d.Syncer.Kind()
	}
	p.Steps = planSteps(p, prev, len(cloud.Licenses) == 0 && len(licensingGroups(prev.Groups)) > 0, o)
	p.Tier0 = adPlan.Tier0
	if p.Tier0 {
		// Design principle 4: Tier 0 objects are outside every workflow, so a
		// template that would make a starter privileged (for example a
		// privileged group) is refused, not merely confirmed.
		p.Checks.add("tier0", "Tier 0", StatusBlock, "This template would make the starter a Tier 0 account (for example through a privileged group). Onboarding never creates Tier 0 accounts; remove the privileged group from the template and grant it as a separate, explicit change.")
	}
	p.Blocked = p.Checks.Blocked || report.Blocked || adPlan.Blocked()
	p.Hash = p.ComputeHash()
	return p, nil
}

func planSteps(p OnboardingPlan, prev template.Preview, groupLicensing bool, o Options) []PlanStep {
	tech, cloudID := p.Technician, firstNonEmpty(p.CloudAccount, "your Microsoft 365 account")
	upn := prev.UserPrincipalName
	var adActions []string
	for _, c := range p.AD.Changes {
		adActions = append(adActions, c.Summary)
	}
	if p.MustChange {
		adActions = append(adActions, "Temporary password, change at next logon; shown once to you and never recorded")
	}
	steps := []PlanStep{{ID: "ad", Title: "Create the account in Active Directory", System: workflow.SystemAD, Identity: tech + " on " + p.DC,
		Target: prev.DN, Actions: adActions}}
	onPrem := p.OnPremisesOnly
	skipAll := func(id, title, system, identity string) PlanStep {
		return PlanStep{ID: id, Title: title, System: system, Identity: identity, Target: upn, Skip: true,
			Actions: []string{"Skipped: the template is on-premises only"}}
	}
	// Mailbox.
	mb := PlanStep{ID: "mailbox", Title: "Create the mailbox", System: workflow.SystemExchange, Identity: tech, Target: upn}
	switch {
	case onPrem:
		mb = skipAll(mb.ID, mb.Title, mb.System, mb.Identity)
	case p.MailboxModel == exonprem.ModelHybridServer || p.MailboxModel == exonprem.ModelHybridTools:
		mb.Actions = []string{"Enable-RemoteMailbox for " + upn + " with the remote routing address " + p.RemoteRoutingAddress +
			" (a fixed script; parameters passed as JSON)", "The mailbox is created in Exchange Online when the license applies"}
	case p.MailboxModel == exonprem.ModelCloudOnly:
		mb.Skip, mb.Actions = true, []string{"Nothing on-premises: Exchange Online only (model A); the license creates the mailbox"}
	default:
		mb.Skip, mb.Actions = true, []string{"The Exchange step is not configured: the license creates the mailbox"}
	}
	steps = append(steps, mb)
	// Sync now and wait.
	sy := PlanStep{ID: "sync", Title: "Sync now", System: workflow.SystemSync, Identity: tech, Target: prev.DN}
	switch {
	case onPrem:
		sy = skipAll(sy.ID, sy.Title, sy.System, sy.Identity)
	case p.SyncKind == dirsync.KindCloud:
		sy.Identity, sy.Actions = cloudID, []string{"Provision the user on demand with Cloud Sync"}
	case p.SyncKind == dirsync.KindConnect:
		sy.Actions = []string{"Start a Connect Sync delta cycle on the sync server"}
	default:
		sy.Skip, sy.Identity, sy.Actions = true, "the scheduled sync cycle", []string{"No sync method is configured: the next scheduled cycle exports the user"}
	}
	steps = append(steps, sy)
	wt := PlanStep{ID: "wait", Title: "Wait for the cloud user", System: workflow.SystemM365, Identity: cloudID, Target: upn,
		Actions: []string{fmt.Sprintf("Check every %s for up to %s for the cloud user linked by source anchor; if it has not appeared, the job waits for Continue", o.Poll, o.Wait)}}
	if onPrem {
		wt = skipAll(wt.ID, wt.Title, wt.System, wt.Identity)
	}
	steps = append(steps, wt)
	// Usage location, licenses, groups.
	ul := PlanStep{ID: "usage-location", Title: "Usage location", System: workflow.SystemM365, Identity: cloudID, Target: upn}
	switch {
	case onPrem:
		ul = skipAll(ul.ID, ul.Title, ul.System, ul.Identity)
	case p.UsageLocation != "":
		ul.Actions = []string{"Set usageLocation to " + p.UsageLocation + " if the cloud user has none after sync"}
	default:
		ul.Skip, ul.Actions = true, []string{"No usage location in the template: left as sync brings it"}
	}
	lic := PlanStep{ID: "licenses", Title: "Assign licenses", System: workflow.SystemM365, Identity: cloudID, Target: upn}
	switch {
	case onPrem:
		lic = skipAll(lic.ID, lic.Title, lic.System, lic.Identity)
	case len(p.Licenses) > 0:
		for _, l := range p.Licenses {
			lic.Actions = append(lic.Actions, "Assign "+l.Label()+" unless already assigned")
		}
	case groupLicensing:
		lic.Skip, lic.Actions = true, []string{"Nothing to assign directly: licensing comes from the AD group (group-based licensing)"}
	default:
		lic.Skip, lic.Actions = true, []string{"The template assigns no licenses"}
	}
	grp := PlanStep{ID: "groups", Title: "Add cloud groups", System: workflow.SystemM365, Identity: cloudID, Target: upn}
	switch {
	case onPrem:
		grp = skipAll(grp.ID, grp.Title, grp.System, grp.Identity)
	case len(p.CloudGroups) > 0:
		for _, g := range p.CloudGroups {
			grp.Actions = append(grp.Actions, "Add to "+g.Name+" ("+g.ID+") unless already a member")
		}
	default:
		grp.Skip, grp.Actions = true, []string{"The template has no cloud groups"}
	}
	vf := PlanStep{ID: "verify", Title: "Verify", System: workflow.SystemM365, Identity: cloudID, Target: upn,
		Actions: []string{"Read the cloud user's licenses and groups back and confirm the planned ones are present"}}
	if onPrem {
		vf = skipAll(vf.ID, vf.Title, vf.System, vf.Identity)
	}
	sheet := PlanStep{ID: "sheet", Title: "Starter sheet", System: workflow.SystemZTG, Identity: tech, Target: prev.DN,
		Actions: []string{"Starter sheet for " + firstNonEmpty(p.Manager, "the manager") + ": name, sign-in name, email, groups, licenses, mailbox and first-logon instructions; never the password"}}
	return append(steps, ul, lic, grp, vf, sheet)
}

func attr(p template.Preview, name string) string {
	if v := attrValues(p, name); len(v) > 0 {
		return v[0]
	}
	return ""
}

func attrValues(p template.Preview, name string) []string {
	for _, a := range p.Attributes {
		if strings.EqualFold(a.Name, name) {
			return a.Values
		}
	}
	return nil
}

// licensingGroups names the template's AD groups that look like license
// groups, for the plan's wording only.
func licensingGroups(groups []string) []string {
	var out []string
	for _, g := range groups {
		name := ad.RDN(g)
		if i := strings.IndexByte(name, '='); i >= 0 {
			name = name[i+1:]
		}
		if strings.Contains(strings.ToLower(name), "licens") {
			out = append(out, name)
		}
	}
	return out
}

func domainOf(addr string) string {
	if i := strings.LastIndexByte(addr, '@'); i >= 0 {
		return strings.ToLower(addr[i+1:])
	}
	return ""
}

func localPart(addr string) string {
	if i := strings.LastIndexByte(addr, '@'); i >= 0 {
		return strings.ToLower(addr[:i])
	}
	return strings.ToLower(addr)
}

func unique(v []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range v {
		k := strings.ToLower(s)
		if s == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, s)
	}
	return out
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
