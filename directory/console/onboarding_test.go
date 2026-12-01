package console

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zerotrustgarage/tools/directory/engine/ad"
	"github.com/zerotrustgarage/tools/directory/engine/demo"
	"github.com/zerotrustgarage/tools/directory/engine/dirsync"
	"github.com/zerotrustgarage/tools/directory/engine/exonprem"
	"github.com/zerotrustgarage/tools/directory/engine/m365"
	"github.com/zerotrustgarage/tools/directory/engine/mirror"
	"github.com/zerotrustgarage/tools/directory/engine/onboarding"
	"github.com/zerotrustgarage/tools/directory/engine/record"
	"github.com/zerotrustgarage/tools/directory/engine/workflow"
)

var starter = map[string]string{"givenName": "Rowan", "sn": "Ellis", "title": "Account Executive", "employeeID": "E5001",
	"manager": "CN=Hana Kowalski,OU=Sales,OU=Staff,OU=Contoso Labs," + demo.Base}

// poll calls Job until the job stops running and returns the last view and
// the password seen on the way (shown once).
func poll(t *testing.T, a *API, id string) (JobView, string) {
	t.Helper()
	var pw string
	end := time.Now().Add(10 * time.Second)
	for time.Now().Before(end) {
		v, err := a.Job(id)
		if err != nil {
			t.Fatal(err)
		}
		if v.Password != "" {
			if pw != "" {
				t.Fatal("the password was shown twice")
			}
			pw = v.Password
		}
		if !v.Running {
			return v, pw
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the job did not stop")
	return JobView{}, ""
}

func jobStates(v JobView) string {
	var s []string
	for _, st := range v.Steps {
		s = append(s, st.ID+":"+st.State)
	}
	return strings.Join(s, " ")
}

func TestDemoOnboardingToALicensedSyncedUser(t *testing.T) {
	s, _ := newDemo(t)
	a := NewAPI(s, nil)
	if _, err := a.OnboardingPlan("Sales staff", starter, "T-1"); err == nil {
		t.Fatal("planned before sign-in")
	}
	s.SignIn(SignInRequest{User: "ztg.tech", Password: DemoPassword})
	r, err := a.OnboardingChecks("Sales staff", starter)
	if err != nil || r.Blocked || r.Warnings != 0 {
		t.Fatalf("checks: %+v %v", r.Checks, err)
	}
	pv, err := a.OnboardingPlan("Sales staff", starter, "T-1")
	if err != nil || pv.Blocked || len(pv.Steps) != 9 || len(pv.AD.Changes) != 4 || pv.CloudAccount != demo.CloudAccount || pv.MailboxModel != "hybrid-tools" {
		t.Fatalf("plan: %+v %v", pv, err)
	}
	if _, err := a.StartOnboarding(pv.ID, "not-the-hash", false); err == nil {
		t.Fatal("started with another hash")
	}
	jv, err := a.StartOnboarding(pv.ID, pv.Hash, false)
	if err != nil || jv.RecordJob != pv.ID || jv.Object != pv.Preview.DN {
		t.Fatalf("start: %+v %v", jv, err)
	}
	if _, err := a.StartOnboarding(pv.ID, pv.Hash, false); err == nil {
		t.Fatal("started the same plan twice")
	}
	v, pw := poll(t, a, jv.ID)
	if v.State != "done" || !v.SheetReady || jobStates(v) != "ad:done mailbox:done sync:done wait:done usage-location:done licenses:done groups:done verify:done sheet:done" {
		t.Fatalf("job: %s %s", jobStates(v), v.Error)
	}
	if pw == "" {
		v, _ = a.Job(jv.ID)
		if v.Password == "" && jv.Password == "" {
			t.Fatal("the temporary password was never shown")
		}
		pw = firstNonEmpty(v.Password, jv.Password)
	}
	if v, _ := a.Job(jv.ID); v.Password != "" {
		t.Fatal("the password is shown again")
	}
	// Licensed, synced, in its cloud group: the mirror pane agrees.
	m, err := a.Mirror(pv.Preview.DN)
	if err != nil || m.Match != mirror.MatchAnchor || len(m.Licenses) != 2 || m.Differences != 0 {
		t.Fatalf("mirror: %+v %v", m, err)
	}
	sheet, err := a.StarterSheet(jv.ID)
	if err != nil || sheet.SignInName != "rowan.ellis@contoso-labs.example" || sheet.Manager != "Hana Kowalski" || len(sheet.Licenses) != 2 {
		t.Fatalf("sheet: %+v %v", sheet, err)
	}
	if strings.Contains(strings.Join(append(append(sheet.FirstLogon, sheet.Mailbox), sheet.Groups...), " "), pw) {
		t.Fatal("password on the starter sheet")
	}
	if jobs := a.Jobs(); len(jobs) != 1 || jobs[0].Password != "" {
		t.Fatalf("jobs: %+v", jobs)
	}
	recs, _ := s.Records(RecordQuery{Text: "", Limit: 2000})
	n := 0
	for _, e := range recs {
		if strings.Contains(e.Note+e.Error+strings.Join(e.After, " "), pw) {
			t.Fatal("password recorded")
		}
		if e.Job == jv.ID && e.Kind == record.KindJob {
			n++
		}
	}
	if n != 20 {
		t.Fatalf("job record entries: %d", n)
	}
	if probs, _ := a.VerifyRecords(); len(probs) != 0 {
		t.Fatalf("chain: %v", probs)
	}
	// Signing out forgets the jobs.
	a.SignOut()
	s.SignIn(SignInRequest{User: "ztg.tech", Password: DemoPassword})
	if len(a.Jobs()) != 0 {
		t.Fatal("jobs survived sign-out")
	}
}

func TestDemoOnboardingBlockedByExhaustedSku(t *testing.T) {
	s, _ := newDemo(t)
	a := NewAPI(s, nil)
	s.SignIn(SignInRequest{User: "ztg.tech", Password: DemoPassword})
	r, err := a.OnboardingChecks("Design engineer", starter)
	if err != nil || !r.Blocked {
		t.Fatalf("checks: %+v %v", r, err)
	}
	found := false
	for _, c := range r.Checks {
		found = found || c.Status == onboarding.StatusBlock && strings.Contains(c.Message, "No VISIOCLIENT licenses are free")
	}
	if !found {
		t.Fatalf("no license block: %+v", r.Checks)
	}
	pv, err := a.OnboardingPlan("Design engineer", starter, "")
	if err != nil || !pv.Blocked {
		t.Fatalf("plan: %+v %v", pv, err)
	}
	if _, err := a.StartOnboarding(pv.ID, pv.Hash, false); err == nil || !strings.Contains(err.Error(), "blocking") {
		t.Fatalf("blocked plan started: %v", err)
	}
	if _, err := a.OnboardingChecks("Security group", map[string]string{"name": "x"}); err == nil {
		t.Fatal("onboarding accepted a group template")
	}
}

func TestDemoOnboardingWaitsThenContinues(t *testing.T) {
	b := NewDemoBackend()
	clock := workflow.NewFakeClock(demo.Now)
	s, err := New(b, Config{DataDir: t.TempDir(), Device: "test-ws", JobClock: clock,
		Onboarding: onboarding.Options{Poll: 15 * time.Second, Wait: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	s.SeedTemplates(demo.Templates())
	a := NewAPI(s, nil)
	s.SignIn(SignInRequest{User: "ztg.tech", Password: DemoPassword})
	// The sync server runs the cycle but the user does not arrive in time.
	export := b.syncer.OnSync
	b.syncer.OnSync = func(context.Context, ad.Object) error { return nil }
	pv, err := a.OnboardingPlan("Finance staff", map[string]string{"givenName": "Quinn", "sn": "Avery", "title": "Analyst", "employeeID": "E5002"}, "T-2")
	if err != nil || pv.Blocked {
		t.Fatalf("plan: %+v %v", pv.Checks, err)
	}
	jv, err := a.StartOnboarding(pv.ID, pv.Hash, false)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if !clock.BlockUntil(1, 5*time.Second) {
			t.Fatalf("not polling for the cloud user (poll %d)", i)
		}
		if v, _ := a.Job(jv.ID); i == 0 && (v.Steps[3].State != "waiting" || v.Steps[3].NextCheck == "") {
			t.Fatalf("wait step: %+v", v.Steps[3])
		}
		clock.Advance(15 * time.Second)
	}
	v, _ := poll(t, a, jv.ID)
	if v.State != "waiting" || !v.CanContinue || !strings.HasPrefix(jobStates(v), "ad:done mailbox:done sync:done wait:waiting usage-location:pending") {
		t.Fatalf("waiting: %s %s", jobStates(v), v.Error)
	}
	// Sync now from the object page exports the user; Continue finishes.
	b.syncer.OnSync = export
	if _, err := a.SyncNow(pv.Preview.DN); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ContinueJob(jv.ID); err != nil {
		t.Fatal(err)
	}
	v, _ = poll(t, a, jv.ID)
	if v.State != "done" || !v.SheetReady {
		t.Fatalf("continued: %s %s", jobStates(v), v.Error)
	}
	if _, err := a.ContinueJob(jv.ID); err == nil {
		t.Fatal("continued a finished job")
	}
}

func TestLiveOnboardingSettingsAndSources(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cloud.json")
	// A cloud.json from before D4 still loads.
	os.WriteFile(path, []byte(`{"m365":{"tenantId":"contoso.example","clientId":"11111111-2222-3333-4444-555555555555","cloud":"commercial"},"sync":{"kind":"connect","server":"srv-entra01"}}`), 0o600)
	c, err := LoadCloudSettings(path)
	if err != nil || c.Exchange != nil || len(c.Sync.Scope) != 0 || c.M365.Onboarding {
		t.Fatalf("old settings: %+v %v", c, err)
	}
	req := SetupRequest{TenantID: "contoso.example", ClientID: "11111111-2222-3333-4444-555555555555", SyncKind: "connect", SyncServer: "srv-entra01",
		Onboarding: true, SyncScope: []string{" OU=Staff,DC=lab,DC=example ", ""}, MailboxModel: "hybrid-tools"}
	if c, _ := req.cloudSettings(); c.Validate() == nil {
		t.Fatal("hybrid model without a server accepted")
	}
	req.ExchangeServer = "srv-file01.lab.example"
	c, ok := req.cloudSettings()
	if !ok || c.Validate() != nil || !c.M365.Onboarding || len(c.Sync.Scope) != 1 || c.Exchange.Model != exonprem.ModelHybridTools {
		t.Fatalf("setup to settings: %+v", c)
	}
	if err := SaveCloudSettings(path, c); err != nil {
		t.Fatal(err)
	}
	if again, err := LoadCloudSettings(path); err != nil || again.Sync.Scope[0] != "OU=Staff,DC=lab,DC=example" {
		t.Fatalf("round trip: %+v %v", again, err)
	}
	if (CloudSettings{Exchange: &ExchangeSettings{Model: "exchange-2003"}}).Validate() == nil {
		t.Fatal("unknown mailbox model accepted")
	}

	// Onboarding off: the cloud writer says so; no model: Exchange not configured.
	base := m365.Settings{TenantID: "contoso-labs.example", ClientID: "11111111-2222-3333-4444-555555555555"}
	off := CloudSettings{M365: &base, Sync: SyncSettings{Kind: dirsync.KindConnect, Server: "srv-entra01"}}
	s, lb, _ := liveWithCloud(t, off, CloudWiring{SyncRunner: &fakeRunner{}})
	if _, err := s.SignIn(SignInRequest{User: `LAB\ztg.tech`, Password: "Right-Pass-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CloudSignIn(); err != nil {
		t.Fatal(err)
	}
	if _, err := lb.CloudWriter(); err == nil || !strings.Contains(err.Error(), "onboarding is not switched on") {
		t.Fatalf("onboarding off: %v", err)
	}
	if _, err := lb.Mailboxer(); err == nil || !strings.Contains(err.Error(), "Exchange step not configured") {
		t.Fatalf("mailboxer: %v", err)
	}
	if lb.SyncScope() != nil {
		t.Fatal("scope without settings")
	}
	// The check shows why, in a sentence.
	r, err := s.OnboardingChecks("Sales staff", starter)
	if err == nil {
		t.Fatalf("no templates seeded, yet checks ran: %+v", r)
	}
	s.SeedTemplates(demo.Templates())
	if r, err = s.OnboardingChecks("Sales staff", starter); err != nil || !r.Blocked || !strings.Contains(fmtChecks(r), "Onboarding is not switched on") {
		t.Fatalf("checks with onboarding off: %+v %v", r.Checks, err)
	}

	on := off
	m := base
	m.Onboarding = true
	on.M365, on.Sync.Scope, on.Exchange = &m, []string{"OU=Staff,DC=lab,DC=example"}, &ExchangeSettings{Model: exonprem.ModelCloudOnly}
	s, lb, _ = liveWithCloud(t, on, CloudWiring{SyncRunner: &fakeRunner{}})
	if !s.CloudStatus().Onboarding {
		t.Fatal("cloud status does not show onboarding")
	}
	if _, err := s.SignIn(SignInRequest{User: `LAB\ztg.tech`, Password: "Right-Pass-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := lb.CloudWriter(); err == nil || !strings.Contains(err.Error(), "sign in to Microsoft 365") {
		t.Fatalf("not signed in: %v", err)
	}
	s.CloudSignIn()
	if w, err := lb.CloudWriter(); err != nil || w.Account() != demo.CloudAccount {
		t.Fatalf("cloud writer: %v", err)
	}
	if mb, err := lb.Mailboxer(); err != nil || mb.Detection().Model != exonprem.ModelCloudOnly {
		t.Fatalf("model A: %v", err)
	}
	if ous, _ := lb.SyncScope().OUs(context.Background()); len(ous) != 1 {
		t.Fatalf("scope: %v", ous)
	}
	hybrid := on
	hybrid.Exchange = &ExchangeSettings{Model: exonprem.ModelHybridServer, Server: "exch01.lab.example"}
	s, lb, _ = liveWithCloud(t, hybrid, CloudWiring{SyncRunner: &fakeRunner{}})
	s.SignIn(SignInRequest{User: `LAB\ztg.tech`, Password: "Right-Pass-1"})
	if mb, err := lb.Mailboxer(); err != nil || mb.Detection().Model != exonprem.ModelHybridServer {
		t.Fatalf("model B: %v", err)
	}
}

func fmtChecks(r onboarding.CheckReport) string {
	var s []string
	for _, c := range r.Checks {
		s = append(s, c.Message)
	}
	return strings.Join(s, " | ")
}

// With the demo's sync latency the new user arrives a moment after Sync now,
// so the job waits for it (as the desktop demo shows) and then finishes.
func TestDemoSyncLatencyWaitsForTheCloudUser(t *testing.T) {
	b := NewDemoBackend()
	b.SetSyncLatency(300 * time.Millisecond)
	s, err := New(b, Config{DataDir: t.TempDir(), Device: "test-ws", Onboarding: onboarding.Options{Poll: 100 * time.Millisecond, Wait: 5 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	s.SeedTemplates(demo.Templates())
	a := NewAPI(s, nil)
	s.SignIn(SignInRequest{User: "ztg.tech", Password: DemoPassword})
	pv, err := a.OnboardingPlan("Sales staff", starter, "T-3")
	if err != nil || pv.Blocked {
		t.Fatalf("plan: %+v %v", pv.Checks, err)
	}
	jv, err := a.StartOnboarding(pv.ID, pv.Hash, false)
	if err != nil {
		t.Fatal(err)
	}
	waited := false
	end := time.Now().Add(5 * time.Second)
	for time.Now().Before(end) {
		v, err := a.Job(jv.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range v.Steps {
			waited = waited || (st.ID == "wait" && st.State == "waiting" && st.NextCheck != "")
		}
		if !v.Running {
			if v.State != "done" || !waited {
				t.Fatalf("job %s (waited %v): %s %s", v.State, waited, jobStates(v), v.Error)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the job did not finish")
}
