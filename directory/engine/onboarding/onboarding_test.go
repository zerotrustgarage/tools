package onboarding

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zerotrustgarage/tools/directory/engine/ad"
	"github.com/zerotrustgarage/tools/directory/engine/demo"
	"github.com/zerotrustgarage/tools/directory/engine/dirsync"
	"github.com/zerotrustgarage/tools/directory/engine/exonprem"
	"github.com/zerotrustgarage/tools/directory/engine/m365"
	"github.com/zerotrustgarage/tools/directory/engine/mirror"
	"github.com/zerotrustgarage/tools/directory/engine/record"
	"github.com/zerotrustgarage/tools/directory/engine/template"
	"github.com/zerotrustgarage/tools/directory/engine/workflow"
)

var ctx = context.Background()

type lab struct {
	dir     *ad.FakeClient
	tenant  *m365.FakeTenant
	syncer  *dirsync.Fake
	mailbox *exonprem.Fake
	deps    Deps
	log     *record.Log
	records string
}

func newLab(t *testing.T) *lab {
	t.Helper()
	dir := demo.NewDirectory()
	ten := demo.NewTenant(dir)
	l := &lab{dir: dir, tenant: ten, syncer: demo.NewSyncer(dir, ten), mailbox: demo.NewMailboxer(), records: t.TempDir()}
	l.deps = Deps{AD: dir, Cloud: ten, Syncer: l.syncer, Mailbox: l.mailbox, Scope: ScopeList(demo.SyncScope()), Now: dir.Now}
	var err error
	if l.log, err = record.Open(l.records, "test", nil); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *lab) session() (Deps, error) { return l.deps, nil }

func tpl(t *testing.T, name string) template.Template {
	t.Helper()
	for _, tp := range demo.Templates() {
		if tp.Name == name {
			return tp
		}
	}
	t.Fatalf("no template %s", name)
	return template.Template{}
}

func form(given, sn string) template.Form {
	return template.Form{"givenName": given, "sn": sn, "title": "Analyst", "employeeID": "E5001",
		"manager": "CN=Hana Kowalski,OU=Sales,OU=Staff,OU=Contoso Labs," + demo.Base}
}

func check(r CheckReport, id string) Check {
	var found []Check
	for _, c := range r.Checks {
		if c.ID == id {
			found = append(found, c)
		}
	}
	if len(found) == 0 {
		return Check{}
	}
	for _, c := range found { // the worst one
		if c.Status == StatusBlock {
			return c
		}
	}
	for _, c := range found {
		if c.Status == StatusWarn {
			return c
		}
	}
	return found[0]
}

func TestChecksAllClearForASalesStarter(t *testing.T) {
	l := newLab(t)
	r, err := Checks(ctx, l.deps, tpl(t, "Sales staff"), form("Rowan", "Ellis"))
	if err != nil || r.Blocked || r.Warnings != 0 {
		t.Fatalf("report: %+v %v", r.Checks, err)
	}
	for _, id := range []string{"names", "scope", "manager", "domains", "soft-match", "licenses", "usage-location", "cloud-groups", "mailbox", "sync"} {
		if c := check(r, id); c.Status != StatusOK {
			t.Errorf("%s: %+v", id, c)
		}
	}
	if c := check(r, "manager"); !strings.Contains(c.Message, "linked in Microsoft 365") {
		t.Fatalf("manager: %+v", c)
	}
}

func TestEachCheckBlocksOrWarns(t *testing.T) {
	l := newLab(t)
	sales := tpl(t, "Sales staff")
	cases := []struct {
		name   string
		deps   func(Deps) Deps
		tp     func(template.Template) template.Template
		f      template.Form
		id     string
		status Status
		text   string
	}{
		{name: "exhausted SKU", tp: func(template.Template) template.Template { return tpl(t, "Design engineer") }, id: "licenses", status: StatusBlock, text: "No VISIOCLIENT licenses are free"},
		{name: "unknown SKU", tp: func(tp template.Template) template.Template {
			tp.Cloud = &template.Cloud{Licenses: []template.LicenseSpec{{SkuPartNumber: "ENTERPRISEPACK"}}, UsageLocation: "US"}
			return tp
		}, id: "licenses", status: StatusBlock, text: "no ENTERPRISEPACK subscription"},
		{name: "unknown plan", tp: func(tp template.Template) template.Template {
			tp.Cloud = &template.Cloud{Licenses: []template.LicenseSpec{{SkuPartNumber: "SPE_E3", DisabledPlans: []string{"NOPE"}}}}
			return tp
		}, id: "licenses", status: StatusBlock, text: "no service plan named NOPE"},
		{name: "soft match", f: form("Sales", "Desk"), id: "soft-match", status: StatusBlock, text: "cloud-only account sales.desk@contoso-labs.example"},
		{name: "unverified domain", tp: func(tp template.Template) template.Template {
			tp.UserPrincipalName = "{givenName}.{sn}@other.example"
			return tp
		}, id: "domains", status: StatusBlock, text: "other.example is not a verified domain"},
		{name: "outside scope", deps: func(d Deps) Deps { d.Scope = ScopeList{"OU=Leavers,OU=Contoso Labs," + demo.Base}; return d },
			id: "scope", status: StatusBlock, text: "outside the sync scope"},
		{name: "scope unknown", deps: func(d Deps) Deps { d.Scope = nil; return d }, id: "scope", status: StatusWarn, text: "not configured"},
		{name: "no cloud", deps: func(d Deps) Deps { d.Cloud, d.CloudNote = nil, "Onboarding is not switched on"; return d },
			id: "microsoft365", status: StatusBlock, text: "Onboarding is not switched on"},
		{name: "hybrid without routing domain", tp: func(tp template.Template) template.Template {
			c := *tp.Cloud
			c.RemoteRoutingDomain = ""
			tp.Cloud = &c
			return tp
		}, id: "mailbox", status: StatusBlock, text: "remote routing domain"},
		{name: "Exchange not configured", deps: func(d Deps) Deps { d.Mailbox, d.MailboxNote = nil, "Exchange step not configured"; return d },
			id: "mailbox", status: StatusBlock, text: "Exchange step not configured"},
		{name: "Exchange not configured, no routing domain", deps: func(d Deps) Deps { d.Mailbox = nil; return d },
			tp: func(tp template.Template) template.Template {
				c := *tp.Cloud
				c.RemoteRoutingDomain = ""
				tp.Cloud = &c
				return tp
			}, id: "mailbox", status: StatusWarn, text: "the license creates the mailbox"},
		{name: "model A", deps: func(d Deps) Deps {
			d.Mailbox = &exonprem.Fake{D: exonprem.Detection{Model: exonprem.ModelCloudOnly}}
			return d
		}, id: "mailbox", status: StatusOK, text: "model A"},
		{name: "manager not linked", f: template.Form{"givenName": "Rowan", "sn": "Ellis", "title": "AE", "employeeID": "E5001",
			"manager": "CN=Farah Haddad,OU=Engineering,OU=Staff,OU=Contoso Labs," + demo.Base}, id: "manager", status: StatusWarn, text: "no linked cloud account"},
		{name: "role-assignable group", tp: func(tp template.Template) template.Template {
			c := *tp.Cloud
			c.CloudGroups = []template.CloudGroup{{ID: demo.GroupHelpdeskAdmins}}
			tp.Cloud = &c
			return tp
		}, id: "cloud-groups", status: StatusBlock, text: "role-assignable"},
		{name: "missing group", tp: func(tp template.Template) template.Template {
			c := *tp.Cloud
			c.CloudGroups = []template.CloudGroup{{ID: "c10d6000-0000-4000-8000-0000000000ff", Name: "Gone"}}
			tp.Cloud = &c
			return tp
		}, id: "cloud-groups", status: StatusBlock, text: "Gone was not found"},
		{name: "no usage location", tp: func(tp template.Template) template.Template {
			tp.Attributes = map[string]string{"company": "Contoso Labs"}
			return tp
		}, id: "usage-location", status: StatusBlock, text: "No usage location"},
		{name: "no sync", deps: func(d Deps) Deps { d.Syncer = nil; return d }, id: "sync", status: StatusWarn, text: "scheduled cycle"},
		{name: "form", f: template.Form{"givenName": "Rowan"}, id: "form", status: StatusBlock, text: "Last name is required"},
		{name: "collision numbering", f: form("Bea", "Okafor"), id: "names", status: StatusWarn, text: "a number was added"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d, tp, f := l.deps, sales, form("Rowan", "Ellis")
			if c.deps != nil {
				d = c.deps(d)
			}
			if c.tp != nil {
				tp = c.tp(tp)
			}
			if c.f != nil {
				f = c.f
			}
			r, err := Checks(ctx, d, tp, f)
			if err != nil {
				t.Fatal(err)
			}
			got := check(r, c.id)
			if got.Status != c.status || !strings.Contains(got.Message, c.text) || r.Blocked != (c.status == StatusBlock) && c.status == StatusBlock {
				t.Fatalf("%s: got %+v\nall: %+v", c.id, got, r.Checks)
			}
		})
	}
}

func TestPlanShowsEveryStepWithSystemAndIdentity(t *testing.T) {
	l := newLab(t)
	p, err := Plan(ctx, l.deps, tpl(t, "Sales staff"), form("Rowan", "Ellis"), "T-42", Options{})
	if err != nil || p.Blocked {
		t.Fatalf("plan: %v %+v", err, p.Checks.Checks)
	}
	var got []string
	for _, s := range p.Steps {
		got = append(got, s.ID+"|"+s.System+"|"+s.Identity)
	}
	want := []string{"ad|Active Directory|LAB\\ztg.tech on dc01.lab.example", "mailbox|Exchange|LAB\\ztg.tech", "sync|Directory sync|LAB\\ztg.tech",
		"wait|Microsoft 365|" + demo.CloudAccount, "usage-location|Microsoft 365|" + demo.CloudAccount, "licenses|Microsoft 365|" + demo.CloudAccount,
		"groups|Microsoft 365|" + demo.CloudAccount, "verify|Microsoft 365|" + demo.CloudAccount, "sheet|ZTG Directory|LAB\\ztg.tech"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("steps:\n%s", strings.Join(got, "\n"))
	}
	if p.AD.ID != p.ID || len(p.AD.Changes) != 4 || p.RemoteRoutingAddress != "rowan.ellis@"+demo.RemoteRoutingDomain || len(p.Licenses) != 2 ||
		p.UsageLocation != "US" || p.Manager != "Hana Kowalski" || p.Hash != p.ComputeHash() {
		t.Fatalf("plan: %+v", p)
	}
	before := p.Hash
	p.Licenses = p.Licenses[:1]
	if p.ComputeHash() == before {
		t.Fatal("the hash does not cover the licenses")
	}
	blocked, err := Plan(ctx, l.deps, tpl(t, "Design engineer"), form("Rowan", "Ellis"), "", Options{})
	if err != nil || !blocked.Blocked {
		t.Fatalf("exhausted SKU plan not blocked: %v", err)
	}
	if _, err := Run(workflow.NewRunner(workflow.Options{Log: l.log}), l.session, blocked, RunOptions{Log: l.log, ReviewedHash: blocked.Hash}); err == nil {
		t.Fatal("ran a blocked plan")
	}
}

func run(t *testing.T, l *lab, r *workflow.Runner, p OnboardingPlan) workflow.Job {
	t.Helper()
	j, err := Run(r, l.session, p, RunOptions{Log: l.log, ReviewedHash: p.Hash, Device: "test", Options: Options{Poll: 15 * time.Second, Wait: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	return waitJob(t, r, j.ID)
}

func waitJob(t *testing.T, r *workflow.Runner, id string) workflow.Job {
	t.Helper()
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	j, err := r.Wait(c, id)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func states(j workflow.Job) string {
	var s []string
	for _, st := range j.Steps {
		s = append(s, st.ID+":"+string(st.State))
	}
	return strings.Join(s, " ")
}

func cloudUserOf(t *testing.T, l *lab, dn string) *m365.User {
	t.Helper()
	o, err := l.dir.Get(ctx, dn)
	if err != nil {
		t.Fatal(err)
	}
	u, err := mirror.Find(ctx, l.tenant, o)
	if err != nil || u == nil {
		t.Fatalf("cloud user of %s: %v", dn, err)
	}
	return u
}

func available(l *lab, part string) int {
	skus, _ := l.tenant.SubscribedSkus(ctx)
	for _, s := range skus {
		if s.PartNumber == part {
			return s.Available()
		}
	}
	return -1
}

func TestFullRunToALicensedSyncedUser(t *testing.T) {
	l := newLab(t)
	r := workflow.NewRunner(workflow.Options{Log: l.log})
	p, err := Plan(ctx, l.deps, tpl(t, "Sales staff"), form("Rowan", "Ellis"), "T-42", Options{})
	if err != nil {
		t.Fatal(err)
	}
	e3 := available(l, "SPE_E3")
	j := run(t, l, r, p)
	if j.State != workflow.JobDone {
		t.Fatalf("job: %s %s", states(j), j.Error)
	}
	if states(j) != "ad:done mailbox:done sync:done wait:done usage-location:done licenses:done groups:done verify:done sheet:done" {
		t.Fatalf("steps: %s", states(j))
	}
	pw := r.TakeSecret(j.ID)
	if len(pw) < 12 || r.TakeSecret(j.ID) != "" {
		t.Fatal("temporary password not returned exactly once")
	}
	u := cloudUserOf(t, l, p.Preview.DN)
	if u.UsageLocation != "US" || len(u.Licenses) != 2 || available(l, "SPE_E3") != e3-1 {
		t.Fatalf("cloud user: %+v", u)
	}
	gs, _ := l.tenant.UserGroups(ctx, u.ID)
	found := false
	for _, g := range gs {
		found = found || g.ID == demo.GroupSalesPipeline
	}
	if !found {
		t.Fatalf("cloud group missing: %+v", gs)
	}
	if l.mailbox.Enabled[p.Preview.UserPrincipalName] != "rowan.ellis@"+demo.RemoteRoutingDomain {
		t.Fatalf("mailbox: %+v", l.mailbox.Enabled)
	}
	step, _ := j.Step("sheet")
	sheet, ok := step.Output.(StarterSheet)
	if !ok || sheet.SignInName != "rowan.ellis@contoso-labs.example" || sheet.Manager != "Hana Kowalski" || len(sheet.Licenses) != 2 ||
		!contains(sheet.Groups, "Sales Pipeline Readers") || !contains(sheet.Groups, "Sales Team") || !strings.Contains(sheet.Mailbox, "remote mailbox") {
		t.Fatalf("sheet: %+v", step.Output)
	}
	entries, err := record.Read(l.records, record.Filter{Job: j.ID})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, e := range entries {
		kinds[e.Kind]++
		if strings.Contains(e.Note+e.Error+strings.Join(e.After, ""), pw) {
			t.Fatal("password recorded")
		}
		if e.Kind == record.KindJob && (e.PlanHash != p.Hash || e.System == "" || e.Technician != `LAB\ztg.tech`) {
			t.Fatalf("job entry: %+v", e)
		}
	}
	if kinds[record.KindJob] != 2+2*9 || kinds[record.KindChange] != 2+4 { // job start/end, 9 steps x 2; AD start/end + 4 changes
		t.Fatalf("record kinds: %v", kinds)
	}
	if probs, _ := record.Verify(l.records); len(probs) != 0 {
		t.Fatalf("chain: %v", probs)
	}
	if strings.Contains(sheet.Mailbox+strings.Join(sheet.FirstLogon, ""), pw) {
		t.Fatal("password on the starter sheet")
	}
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func TestWaitingPathAndContinue(t *testing.T) {
	l := newLab(t)
	real := l.syncer
	l.deps.Syncer = &dirsync.Fake{K: dirsync.KindConnect} // the cycle runs but does not export the user
	clock := workflow.NewFakeClock(demo.Now)
	r := workflow.NewRunner(workflow.Options{Log: l.log, Clock: clock})
	p, err := Plan(ctx, l.deps, tpl(t, "Finance staff"), form("Quinn", "Avery"), "T-7", Options{})
	if err != nil || p.Blocked {
		t.Fatalf("plan: %v %+v", err, p.Checks.Checks)
	}
	j, err := Run(r, l.session, p, RunOptions{Log: l.log, ReviewedHash: p.Hash, Options: Options{Poll: 15 * time.Second, Wait: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if !clock.BlockUntil(1, 5*time.Second) {
			t.Fatalf("poll %d did not happen: %s", i, states(j))
		}
		clock.Advance(15 * time.Second)
	}
	j = waitJob(t, r, j.ID)
	if j.State != workflow.JobWaiting || !j.CanContinue() ||
		states(j) != "ad:done mailbox:done sync:done wait:waiting usage-location:pending licenses:pending groups:pending verify:pending sheet:pending" {
		t.Fatalf("waiting: %s %s", states(j), j.Error)
	}
	// The next cycle exports the user; Continue checks again and finishes.
	o, _ := l.dir.Get(ctx, p.Preview.DN)
	if _, err := real.SyncNow(ctx, o); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Continue(j.ID); err != nil {
		t.Fatal(err)
	}
	j = waitJob(t, r, j.ID)
	if j.State != workflow.JobDone {
		t.Fatalf("continued: %s %s", states(j), j.Error)
	}
	// Group-based licensing: no direct license step, the license came with the group.
	if s, _ := j.Step("licenses"); s.State != workflow.StepSkipped {
		t.Fatalf("licenses: %+v", s)
	}
	u := cloudUserOf(t, l, p.Preview.DN)
	if len(u.Licenses) != 1 || !u.Licenses[0].ViaGroup {
		t.Fatalf("group license: %+v", u.Licenses)
	}
}

func TestContinueIsIdempotentAfterFailures(t *testing.T) {
	l := newLab(t)
	r := workflow.NewRunner(workflow.Options{Log: l.log})
	p, err := Plan(ctx, l.deps, tpl(t, "Sales staff"), form("Rowan", "Ellis"), "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	// The second AD group fails once; the cloud group add is refused once.
	stamp := l.dir.FailOn
	failGroup := atomic.Bool{}
	failGroup.Store(true)
	l.dir.FailOn = func(op, dn string) error {
		if op == "modify" && strings.HasPrefix(dn, "CN=All Staff,") && failGroup.Load() {
			return ad.ErrInsufficientRights
		}
		if stamp != nil {
			return stamp(op, dn)
		}
		return nil
	}
	j := run(t, l, r, p)
	if j.State != workflow.JobFailed || !strings.HasPrefix(states(j), "ad:failed mailbox:pending") {
		t.Fatalf("first run: %s %s", states(j), j.Error)
	}
	if r.TakeSecret(j.ID) == "" {
		t.Fatal("the password of a created account was lost when a later AD change failed")
	}
	failGroup.Store(false)
	l.tenant.Forbid["AddGroupMember"] = true
	if _, err := r.Continue(j.ID); err != nil {
		t.Fatal(err)
	}
	j = waitJob(t, r, j.ID)
	if j.State != workflow.JobFailed || !strings.Contains(states(j), "licenses:done groups:failed") {
		t.Fatalf("second run: %s %s", states(j), j.Error)
	}
	if s, _ := j.Step("ad"); !strings.Contains(s.Detail, "missing") {
		t.Fatalf("AD finish: %+v", s)
	}
	e3 := available(l, "SPE_E3")
	delete(l.tenant.Forbid, "AddGroupMember")
	if _, err := r.Continue(j.ID); err != nil {
		t.Fatal(err)
	}
	j = waitJob(t, r, j.ID)
	if j.State != workflow.JobDone || available(l, "SPE_E3") != e3 {
		t.Fatalf("third run: %s %s", states(j), j.Error)
	}
	// Running the cloud steps again changes nothing.
	jj := &job{p: p, o: RunOptions{Options: Options{}.withDefaults()}, session: l.session, adStarted: true}
	for _, step := range []func(context.Context) (workflow.Outcome, error){jj.ad, jj.usageLocation, jj.licenses, jj.groups, jj.verify} {
		if out, err := step(ctx); err != nil || out.State == workflow.StepWaiting {
			t.Fatalf("re-run: %+v %v", out, err)
		}
	}
	if available(l, "SPE_E3") != e3 {
		t.Fatal("a re-run consumed another license")
	}
	u := cloudUserOf(t, l, p.Preview.DN)
	if len(u.Licenses) != 2 {
		t.Fatalf("licenses after re-run: %+v", u.Licenses)
	}
}

func TestOnPremisesOnlyTemplateSkipsTheCloud(t *testing.T) {
	l := newLab(t)
	l.deps.Cloud, l.deps.Syncer = nil, nil // not needed
	tp := tpl(t, "Operations staff")
	tp.Groups = tp.Groups[:2]
	tp.Cloud = &template.Cloud{OnPremisesOnly: true}
	p, err := Plan(ctx, l.deps, tp, form("Sam", "Lee"), "", Options{})
	if err != nil || p.Blocked {
		t.Fatalf("plan: %v %+v", err, p.Checks.Checks)
	}
	j := run(t, l, workflow.NewRunner(workflow.Options{Log: l.log}), p)
	if j.State != workflow.JobDone ||
		states(j) != "ad:done mailbox:skipped sync:skipped wait:skipped usage-location:skipped licenses:skipped groups:skipped verify:skipped sheet:done" {
		t.Fatalf("job: %s %s", states(j), j.Error)
	}
	s, _ := j.Step("sheet")
	if sheet := s.Output.(StarterSheet); !strings.Contains(sheet.Mailbox, "on-premises only") {
		t.Fatalf("sheet: %+v", sheet)
	}
}

func TestRunRefusesChangedPlansAndOtherAccounts(t *testing.T) {
	l := newLab(t)
	r := workflow.NewRunner(workflow.Options{Log: l.log})
	p, err := Plan(ctx, l.deps, tpl(t, "Sales staff"), form("Rowan", "Ellis"), "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(r, l.session, p, RunOptions{Log: l.log, ReviewedHash: "other"}); err == nil {
		t.Fatal("ran a plan that was not the reviewed one")
	}
	changed := p
	changed.CloudGroups = nil
	if _, err := Run(r, l.session, changed, RunOptions{Log: l.log, ReviewedHash: p.Hash}); err == nil {
		t.Fatal("ran a changed plan")
	}
	other := func() (Deps, error) {
		d := l.deps
		d.AD = renamed{l.dir}
		return d, nil
	}
	j, err := Run(r, other, p, RunOptions{Log: l.log, ReviewedHash: p.Hash})
	if err != nil {
		t.Fatal(err)
	}
	if j = waitJob(t, r, j.ID); j.State != workflow.JobFailed || !strings.Contains(j.Error, "only that account") {
		t.Fatalf("other account: %s %s", states(j), j.Error)
	}
	if _, err := l.dir.Get(ctx, p.Preview.DN); !errors.Is(err, ad.ErrNotFound) {
		t.Fatal("the account was created by another technician's session")
	}
}

type renamed struct{ *ad.FakeClient }

func (renamed) Identity() string { return `LAB\kofi.asante` }

func TestTemplateMakingTier0IsRefused(t *testing.T) {
	l := newLab(t)
	tp := tpl(t, "Sales staff")
	tp.Groups = append(tp.Groups, "CN=Domain Admins,CN=Users,"+demo.Base)
	p, err := Plan(ctx, l.deps, tp, form("Rowan", "Ellis"), "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range p.Checks.Checks {
		found = found || (c.ID == "tier0" && c.Status == StatusBlock)
	}
	if !p.Tier0 || !p.Blocked || !found {
		t.Fatalf("a template adding Domain Admins must be blocked as Tier 0: tier0=%v blocked=%v checks=%+v", p.Tier0, p.Blocked, p.Checks.Checks)
	}
}
