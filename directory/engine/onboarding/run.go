package onboarding

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/zerotrustgarage/tools/directory/engine/ad"
	"github.com/zerotrustgarage/tools/directory/engine/apply"
	"github.com/zerotrustgarage/tools/directory/engine/dirsync"
	"github.com/zerotrustgarage/tools/directory/engine/exonprem"
	"github.com/zerotrustgarage/tools/directory/engine/m365"
	"github.com/zerotrustgarage/tools/directory/engine/mirror"
	"github.com/zerotrustgarage/tools/directory/engine/plan"
	"github.com/zerotrustgarage/tools/directory/engine/record"
	"github.com/zerotrustgarage/tools/directory/engine/workflow"
)

// StarterSheet is what the manager receives (runbook R14). It never holds
// the password.
type StarterSheet struct {
	Name       string    `json:"name"`
	SignInName string    `json:"signInName"`
	Account    string    `json:"account"` // sAMAccountName
	Email      string    `json:"email,omitempty"`
	Title      string    `json:"title,omitempty"`
	Department string    `json:"department,omitempty"`
	Manager    string    `json:"manager,omitempty"`
	Groups     []string  `json:"groups"`
	Licenses   []string  `json:"licenses"`
	Mailbox    string    `json:"mailbox"`
	FirstLogon []string  `json:"firstLogon"`
	Ticket     string    `json:"ticket,omitempty"`
	Job        string    `json:"job"`
	Prepared   time.Time `json:"prepared"`
}

// RunOptions carry the confirmations and the people named in the record.
type RunOptions struct {
	Log *record.Log
	// ReviewedHash is the plan hash the technician reviewed.
	ReviewedHash string
	// ConfirmTier0 is the second confirmation for a plan touching Tier 0.
	ConfirmTier0 bool
	Requester    string
	Method       string
	Device       string
	Options
}

// Session returns the signed-in technician's connections when a step runs,
// so Continue after a new Microsoft 365 sign-in uses the new session.
type Session func() (Deps, error)

// Run validates the reviewed plan and starts the job on r. Each step checks
// that the session still belongs to the technician who built the plan.
func Run(r *workflow.Runner, session Session, p OnboardingPlan, o RunOptions) (workflow.Job, error) {
	o.Options = o.Options.withDefaults()
	switch {
	case o.Log == nil:
		return workflow.Job{}, errors.New("a change record is required before anything is written")
	case p.Blocked:
		return workflow.Job{}, errors.New("the plan has blocking checks or warnings and cannot run")
	case p.Hash == "" || p.Hash != p.ComputeHash():
		return workflow.Job{}, errors.New("the plan is incomplete or was changed; build it again")
	case o.ReviewedHash != p.Hash:
		return workflow.Job{}, errors.New("the plan changed after it was reviewed; build and review it again")
	case p.Tier0:
		// Design principle 4: no workflow creates or changes a Tier 0 object.
		return workflow.Job{}, errors.New("onboarding never creates Tier 0 accounts; remove the privileged group from the template")
	}
	j := &job{p: p, o: o, session: session}
	spec := workflow.Spec{ID: p.ID, Kind: Kind, Title: p.Title, Ticket: p.Ticket, Technician: p.Technician,
		Requester: firstNonEmpty(o.Requester, p.Technician), DC: p.DC, PlanHash: p.Hash, Method: o.Method, Device: o.Device}
	run := map[string]func(context.Context) (workflow.Outcome, error){
		"ad": j.ad, "mailbox": j.mailbox, "sync": j.sync, "wait": j.wait, "usage-location": j.usageLocation,
		"licenses": j.licenses, "groups": j.groups, "verify": j.verify, "sheet": j.sheet,
	}
	for _, s := range p.Steps {
		fn := run[s.ID]
		if fn == nil {
			return workflow.Job{}, fmt.Errorf("unknown step %q in the plan", s.ID)
		}
		if s.Skip {
			fn = skipped(s)
		}
		spec.Steps = append(spec.Steps, workflow.Def{ID: s.ID, Title: s.Title, System: s.System, Identity: s.Identity, Target: s.Target, Run: fn})
	}
	return r.Start(spec)
}

func skipped(s PlanStep) func(context.Context) (workflow.Outcome, error) {
	return func(context.Context) (workflow.Outcome, error) {
		return workflow.Skipped(strings.Join(s.Actions, "; ")), nil
	}
}

// job is the state the steps share. The runner runs one step at a time, and
// Continue starts only after the previous run stopped.
type job struct {
	p         OnboardingPlan
	o         RunOptions
	session   Session
	adStarted bool
	cloudID   string
	mailboxed string // the mailbox line for the starter sheet
	licNames  []string
	grpNames  []string
}

func (j *job) deps(cloud bool) (Deps, error) {
	d, err := j.session()
	if err != nil {
		return d, err
	}
	if d.AD == nil {
		return d, errors.New("sign in first")
	}
	if !strings.EqualFold(d.AD.Identity(), j.p.Technician) {
		return d, fmt.Errorf("the session belongs to %s, but %s built this plan; only that account can run it", d.AD.Identity(), j.p.Technician)
	}
	if cloud {
		if d.Cloud == nil {
			return d, errors.New(firstNonEmpty(d.CloudNote, "sign in to Microsoft 365 to run the cloud steps"))
		}
		if !strings.EqualFold(d.Cloud.Account(), j.p.CloudAccount) {
			return d, fmt.Errorf("signed in to Microsoft 365 as %s, but the plan was built as %s; sign in as that account", d.Cloud.Account(), j.p.CloudAccount)
		}
	}
	return d, nil
}

func (j *job) applyOptions(hash string) apply.Options {
	return apply.Options{Log: j.o.Log, ReviewedHash: hash, ConfirmTier0: j.o.ConfirmTier0, Requester: firstNonEmpty(j.o.Requester, j.p.Technician),
		Method: j.o.Method, Device: j.o.Device}
}

// ad applies the AD plan. On Continue after a partial run it adds only the
// group memberships that are still missing.
func (j *job) ad(ctx context.Context) (workflow.Outcome, error) {
	d, err := j.deps(false)
	if err != nil {
		return workflow.Outcome{}, err
	}
	dn := j.p.Preview.DN
	if !j.adStarted {
		if _, err := d.AD.Get(ctx, dn); err == nil {
			return workflow.Outcome{}, errors.New("an object named " + ad.RDN(dn) + " now exists in that OU; build the plan again")
		} else if !errors.Is(err, ad.ErrNotFound) {
			return workflow.Outcome{}, err
		}
		j.adStarted = true
		res, err := apply.Run(ctx, d.AD, j.p.AD, j.applyOptions(j.p.AD.Hash()))
		pw := password(res)
		if err != nil {
			if len(res.Steps) == 0 {
				j.adStarted = false // refused before anything was written
			}
			return workflow.Outcome{Secret: pw}, err
		}
		if !res.OK {
			return workflow.Outcome{Secret: pw}, stepFailure(res)
		}
		groups := len(j.p.AD.Changes) - 1
		detail := fmt.Sprintf("Created %s and added it to %d groups.", ad.RDN(dn), groups)
		if pw != "" {
			detail += " The temporary password is shown to you once."
		}
		return workflow.Outcome{Detail: detail, Secret: pw}, nil
	}
	o, err := d.AD.Get(ctx, dn)
	if err != nil {
		return workflow.Outcome{}, fmt.Errorf("the new account could not be read: %w", err)
	}
	if uac, _ := strconv.ParseInt(o.First("useraccountcontrol"), 10, 64); j.p.Enable && uac&ad.UACAccountDisable != 0 {
		return workflow.Outcome{}, errors.New("the account exists but is still disabled, so its password or enable step did not finish; reset the password and enable it from the object page, then Continue")
	}
	b := plan.NewBuilder(d.AD, "Finish "+j.p.Title, j.p.Ticket, plan.Options{})
	for _, c := range j.p.AD.Changes {
		if c.Kind == plan.KindAddMember {
			b.AddMember(ctx, c.DN, c.Target)
		}
	}
	rest, err := b.Build()
	if err != nil {
		return workflow.Outcome{}, err
	}
	if len(rest.Changes) == 0 {
		return workflow.Done("The account and its groups are already in place."), nil
	}
	if rest.Blocked() {
		var msgs []string
		for _, w := range rest.Warnings {
			msgs = append(msgs, w.Message)
		}
		return workflow.Outcome{}, errors.New(strings.Join(msgs, " "))
	}
	rest.ID = j.p.ID
	res, err := apply.Run(ctx, d.AD, rest, j.applyOptions(rest.Hash()))
	if err != nil {
		return workflow.Outcome{}, err
	}
	if !res.OK {
		return workflow.Outcome{}, stepFailure(res)
	}
	return workflow.Done(fmt.Sprintf("Added the %d group memberships that were missing.", len(rest.Changes))), nil
}

func password(res apply.Result) string {
	for _, s := range res.Steps {
		if s.Password != "" {
			return s.Password
		}
	}
	return ""
}

func stepFailure(res apply.Result) error {
	for _, s := range res.Steps {
		if s.Status == apply.StatusFailed {
			return fmt.Errorf("%s: %s", s.Change.Summary, s.Error)
		}
	}
	return errors.New("an AD change did not complete")
}

func (j *job) mailbox(ctx context.Context) (workflow.Outcome, error) {
	if j.p.MailboxModel != exonprem.ModelHybridServer && j.p.MailboxModel != exonprem.ModelHybridTools {
		return workflow.Skipped("Nothing on-premises; the license creates the mailbox."), nil
	}
	d, err := j.deps(false)
	if err != nil {
		return workflow.Outcome{}, err
	}
	if d.Mailbox == nil {
		return workflow.Outcome{}, errors.New(firstNonEmpty(d.MailboxNote, "Exchange step not configured"))
	}
	if m := d.Mailbox.Detection().Model; m != j.p.MailboxModel {
		return workflow.Outcome{}, fmt.Errorf("the mailbox model is now %q, but the plan was built for %q; build the plan again", m, j.p.MailboxModel)
	}
	rra := j.p.RemoteRoutingAddress
	upn := j.p.Preview.UserPrincipalName
	o, err := d.AD.Get(ctx, j.p.Preview.DN)
	if err != nil {
		return workflow.Outcome{}, err
	}
	if strings.EqualFold(strings.TrimPrefix(strings.TrimPrefix(o.First("targetaddress"), "SMTP:"), "smtp:"), rra) {
		j.mailboxed = "Exchange Online mailbox (hybrid remote mailbox, routing address " + rra + ")"
		return workflow.Done("The user already has a remote mailbox with " + rra + "."), nil
	}
	res, err := d.Mailbox.EnableRemoteMailbox(ctx, upn, rra)
	if err != nil {
		return workflow.Outcome{}, err
	}
	j.mailboxed = "Exchange Online mailbox (hybrid remote mailbox, routing address " + rra + ")"
	return workflow.Done(firstNonEmpty(res.Message, "Remote mailbox enabled") + " with " + firstNonEmpty(res.RemoteRoutingAddress, rra) + "."), nil
}

func (j *job) sync(ctx context.Context) (workflow.Outcome, error) {
	d, err := j.deps(j.p.SyncKind == dirsync.KindCloud)
	if err != nil {
		return workflow.Outcome{}, err
	}
	if d.Syncer == nil {
		return workflow.Outcome{}, errors.New(firstNonEmpty(d.SyncNote, "no sync method is configured"))
	}
	o, err := d.AD.Get(ctx, j.p.Preview.DN)
	if err != nil {
		return workflow.Outcome{}, err
	}
	res, err := d.Syncer.SyncNow(ctx, o)
	if errors.Is(err, dirsync.ErrBusy) {
		return workflow.Done("A sync cycle was already running; the user is exported by it or the next one."), nil
	}
	if err != nil {
		return workflow.Outcome{}, err
	}
	return workflow.Done(res.Message + "."), nil
}

// cloudUser finds the starter's cloud user by source anchor (design 7).
func (j *job) cloudUser(ctx context.Context, d Deps) (*m365.User, error) {
	o, err := d.AD.Get(ctx, j.p.Preview.DN)
	if err != nil {
		return nil, err
	}
	u, err := mirror.Find(ctx, d.Cloud, o)
	if err != nil || u == nil {
		return u, err
	}
	j.cloudID = u.ID
	return u, nil
}

func (j *job) mustCloudUser(ctx context.Context, d Deps) (*m365.User, error) {
	u, err := j.cloudUser(ctx, d)
	if err == nil && u == nil {
		err = errors.New("the cloud user is no longer linked to the AD account")
	}
	return u, err
}

func (j *job) wait(ctx context.Context) (workflow.Outcome, error) {
	d, err := j.deps(true)
	if err != nil {
		return workflow.Outcome{}, err
	}
	u, err := j.cloudUser(ctx, d)
	if err != nil {
		return workflow.Outcome{}, err
	}
	if u == nil {
		return workflow.Waiting("The cloud user has not appeared yet.", j.o.Poll, j.o.Wait), nil
	}
	detail := "Found " + u.UserPrincipalName + ", linked by source anchor."
	for _, e := range u.ProvisioningErrors {
		detail += " Sync reports a problem with " + e.PropertyName + " (" + e.Value + ")."
	}
	return workflow.Done(detail), nil
}

func (j *job) usageLocation(ctx context.Context) (workflow.Outcome, error) {
	d, err := j.deps(true)
	if err != nil {
		return workflow.Outcome{}, err
	}
	u, err := j.mustCloudUser(ctx, d)
	if err != nil {
		return workflow.Outcome{}, err
	}
	if u.UsageLocation != "" {
		return workflow.Done("Already " + u.UsageLocation + "."), nil
	}
	if err := d.Cloud.SetUsageLocation(ctx, u.ID, j.p.UsageLocation); err != nil {
		return workflow.Outcome{}, err
	}
	if u, err = j.mustCloudUser(ctx, d); err != nil {
		return workflow.Outcome{}, err
	}
	if !strings.EqualFold(u.UsageLocation, j.p.UsageLocation) {
		return workflow.Outcome{}, errors.New("the usage location did not read back as " + j.p.UsageLocation)
	}
	return workflow.Done("Set to " + j.p.UsageLocation + "."), nil
}

func (j *job) licenses(ctx context.Context) (workflow.Outcome, error) {
	d, err := j.deps(true)
	if err != nil {
		return workflow.Outcome{}, err
	}
	u, err := j.mustCloudUser(ctx, d)
	if err != nil {
		return workflow.Outcome{}, err
	}
	var add []m365.LicenseAssignment
	var added, had []string
	for _, l := range j.p.Licenses {
		if hasLicense(u, l.SkuID) {
			had = append(had, l.SkuPartNumber)
			continue
		}
		add = append(add, m365.LicenseAssignment{SkuID: l.SkuID, DisabledPlans: l.DisabledPlanIDs})
		added = append(added, l.Label())
	}
	if len(add) == 0 {
		return workflow.Done("Already assigned: " + strings.Join(had, ", ") + "."), nil
	}
	if err := d.Cloud.AssignLicenses(ctx, u.ID, add, nil); err != nil {
		switch {
		case errors.Is(err, m365.ErrNoLicensesAvailable):
			return workflow.Outcome{}, fmt.Errorf("no free licenses are left for %s; free one or buy more, then Continue (%w)", strings.Join(added, ", "), err)
		case errors.Is(err, m365.ErrNoUsageLocation):
			return workflow.Outcome{}, fmt.Errorf("the cloud user has no usage location; set one, then Continue (%w)", err)
		}
		return workflow.Outcome{}, err
	}
	detail := "Assigned " + strings.Join(added, ", ") + "."
	if len(had) > 0 {
		detail += " Already assigned: " + strings.Join(had, ", ") + "."
	}
	return workflow.Done(detail), nil
}

func hasLicense(u *m365.User, skuID string) bool {
	for _, l := range u.Licenses {
		if strings.EqualFold(l.SkuID, skuID) {
			return true
		}
	}
	return false
}

func (j *job) groups(ctx context.Context) (workflow.Outcome, error) {
	d, err := j.deps(true)
	if err != nil {
		return workflow.Outcome{}, err
	}
	u, err := j.mustCloudUser(ctx, d)
	if err != nil {
		return workflow.Outcome{}, err
	}
	var names []string
	for _, g := range j.p.CloudGroups {
		if err := d.Cloud.AddGroupMember(ctx, g.ID, u.ID); err != nil {
			return workflow.Outcome{}, fmt.Errorf("add to %s: %w", g.Name, err)
		}
		names = append(names, g.Name)
	}
	return workflow.Done("Member of " + strings.Join(names, ", ") + "."), nil
}

func (j *job) verify(ctx context.Context) (workflow.Outcome, error) {
	d, err := j.deps(true)
	if err != nil {
		return workflow.Outcome{}, err
	}
	u, err := j.mustCloudUser(ctx, d)
	if err != nil {
		return workflow.Outcome{}, err
	}
	gs, err := d.Cloud.UserGroups(ctx, u.ID)
	if err != nil {
		return workflow.Outcome{}, err
	}
	var missing []string
	for _, l := range j.p.Licenses {
		if !hasLicense(u, l.SkuID) {
			missing = append(missing, "license "+l.SkuPartNumber)
		}
	}
	member := map[string]bool{}
	for _, g := range gs {
		member[strings.ToLower(g.ID)] = true
	}
	for _, g := range j.p.CloudGroups {
		if !member[strings.ToLower(g.ID)] {
			missing = append(missing, "group "+g.Name)
		}
	}
	if len(missing) > 0 {
		return workflow.Waiting("Microsoft 365 does not show "+strings.Join(missing, ", ")+" yet.", j.o.Poll, j.o.VerifyWait), nil
	}
	j.licNames = nil
	for _, l := range u.Licenses {
		name := firstNonEmpty(l.SkuPartNumber, l.SkuID)
		if l.ViaGroup {
			name += " (group-based licensing)"
		}
		j.licNames = append(j.licNames, name)
	}
	j.grpNames = nil
	for _, g := range j.p.CloudGroups {
		j.grpNames = append(j.grpNames, g.Name)
	}
	detail := "Licenses and cloud groups are in place."
	if len(u.Licenses) == 0 {
		detail = "Cloud groups are in place. No license is showing yet: group-based licensing can take a few minutes, and the mailbox follows the license."
	}
	return workflow.Done(detail), nil
}

func (j *job) sheet(ctx context.Context) (workflow.Outcome, error) {
	if _, err := j.deps(false); err != nil {
		return workflow.Outcome{}, err
	}
	p := j.p.Preview
	s := StarterSheet{Name: firstNonEmpty(p.DisplayName, p.CN), SignInName: p.UserPrincipalName, Account: p.SAMAccountName, Email: p.Mail,
		Title: attr(p, "title"), Department: attr(p, "department"), Manager: j.p.Manager, Ticket: j.p.Ticket, Job: j.p.ID,
		Groups: []string{}, Licenses: append([]string{}, j.licNames...), Prepared: j.now()}
	for _, g := range p.Groups {
		s.Groups = append(s.Groups, strings.TrimPrefix(ad.RDN(g), "CN="))
	}
	s.Groups = append(s.Groups, j.grpNames...)
	switch {
	case j.p.OnPremisesOnly:
		s.Mailbox = "No Microsoft 365 mailbox: this account is on-premises only."
	case j.mailboxed != "":
		s.Mailbox = j.mailboxed + "; it is ready once the license applies."
	case p.Mail != "":
		s.Mailbox = "Exchange Online mailbox " + p.Mail + ", created when the license applies; this can take some minutes."
	default:
		s.Mailbox = "No email address was set."
	}
	s.FirstLogon = []string{"Sign in with " + p.UserPrincipalName + " on a company computer or in Microsoft 365 (Outlook, Teams)."}
	if j.p.MustChange {
		s.FirstLogon = append(s.FirstLogon, "The technician gives the temporary password to the starter in person or by a separate channel; it is not on this sheet. Windows asks for a new password at the first sign-in.")
	}
	if !j.p.OnPremisesOnly {
		s.FirstLogon = append(s.FirstLogon, "Register a sign-in method for multifactor authentication when Microsoft 365 asks.")
	}
	if !j.p.Enable {
		s.FirstLogon = append(s.FirstLogon, "The account is disabled until the start date; the service desk enables it.")
	}
	return workflow.Outcome{State: workflow.StepDone, Detail: "Starter sheet ready for " + firstNonEmpty(s.Manager, "the manager") + ".", Output: s}, nil
}

func (j *job) now() time.Time {
	if d, err := j.session(); err == nil {
		return d.now()
	}
	return time.Now().UTC()
}
