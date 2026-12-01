package console

import (
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zerotrustgarage/tools/directory/engine/onboarding"
	"github.com/zerotrustgarage/tools/directory/engine/template"
	"github.com/zerotrustgarage/tools/directory/engine/workflow"
)

// OnboardingPlanView is the whole onboarding job for review (design 8.2a):
// the checks, the AD changes and every step with its system and identity.
type OnboardingPlanView struct {
	ID                   string                   `json:"id"`
	Hash                 string                   `json:"hash"`
	Title                string                   `json:"title"`
	Template             string                   `json:"template"`
	TemplateVersion      int                      `json:"templateVersion"`
	Ticket               string                   `json:"ticket,omitempty"`
	Technician           string                   `json:"technician"`
	CloudAccount         string                   `json:"cloudAccount,omitempty"`
	DC                   string                   `json:"dc"`
	Preview              template.Preview         `json:"preview"`
	Checks               onboarding.CheckReport   `json:"checks"`
	AD                   PlanView                 `json:"ad"`
	Steps                []onboarding.PlanStep    `json:"steps"`
	OnPremisesOnly       bool                     `json:"onPremisesOnly"`
	UsageLocation        string                   `json:"usageLocation,omitempty"`
	Licenses             []onboarding.LicensePlan `json:"licenses"`
	CloudGroups          []onboarding.GroupPlan   `json:"cloudGroups"`
	MailboxModel         string                   `json:"mailboxModel,omitempty"`
	RemoteRoutingAddress string                   `json:"remoteRoutingAddress,omitempty"`
	Manager              string                   `json:"manager,omitempty"`
	// Blocked: a check or an AD warning blocks the plan. Tier0: starting
	// needs the second confirmation.
	Blocked bool `json:"blocked"`
	Tier0   bool `json:"tier0"`
}

// JobStepView is one step of a job. Times are RFC 3339 or empty.
type JobStepView struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	System    string `json:"system"`
	Identity  string `json:"identity,omitempty"`
	Target    string `json:"target,omitempty"`
	State     string `json:"state"` // pending, running, done, failed, skipped, waiting
	Detail    string `json:"detail,omitempty"`
	Error     string `json:"error,omitempty"`
	Started   string `json:"started,omitempty"`
	Finished  string `json:"finished,omitempty"`
	NextCheck string `json:"nextCheck,omitempty"`
	Deadline  string `json:"deadline,omitempty"`
	Attempts  int    `json:"attempts,omitempty"`
}

// JobView is a job as the window polls it.
type JobView struct {
	ID         string        `json:"id"`
	Kind       string        `json:"kind"`
	Title      string        `json:"title"`
	Ticket     string        `json:"ticket,omitempty"`
	Technician string        `json:"technician"`
	DC         string        `json:"dc,omitempty"`
	PlanHash   string        `json:"planHash"`
	State      string        `json:"state"` // running, done, failed, waiting
	Error      string        `json:"error,omitempty"`
	Running    bool          `json:"running"`
	Started    string        `json:"started"`
	Finished   string        `json:"finished,omitempty"`
	Steps      []JobStepView `json:"steps"`
	// CanContinue: Continue re-checks and runs only what is still to do.
	CanContinue bool `json:"canContinue"`
	// Password is the new account's temporary password. It is set only in
	// the first view returned to the technician after the AD step ran, then
	// forgotten; it is never recorded or on the starter sheet.
	Password string `json:"password,omitempty"`
	// RecordJob is the job's ID in the change record (Records text filter).
	RecordJob string `json:"recordJob"`
	// Object is the new account's DN; SheetReady says StarterSheet works.
	Object     string `json:"object,omitempty"`
	SheetReady bool   `json:"sheetReady"`
}

func stamp(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func jobView(j workflow.Job) JobView {
	v := JobView{ID: j.ID, Kind: j.Kind, Title: j.Title, Ticket: j.Ticket, Technician: j.Technician, DC: j.DC, PlanHash: j.PlanHash,
		State: string(j.State), Error: j.Error, Running: j.Running, Started: stamp(&j.Started), Finished: stamp(j.Finished),
		CanContinue: j.CanContinue(), RecordJob: j.ID, Steps: []JobStepView{}}
	for _, s := range j.Steps {
		v.Steps = append(v.Steps, JobStepView{ID: s.ID, Title: s.Title, System: s.System, Identity: s.Identity, Target: s.Target,
			State: string(s.State), Detail: s.Detail, Error: s.Error, Started: stamp(s.Started), Finished: stamp(s.Finished),
			NextCheck: stamp(s.NextCheck), Deadline: stamp(s.Deadline), Attempts: s.Attempts})
		if s.ID == "ad" {
			v.Object = s.Target
		}
		if _, ok := s.Output.(onboarding.StarterSheet); ok && s.ID == "sheet" {
			v.SheetReady = true
		}
	}
	return v
}

func onboardingView(p onboarding.OnboardingPlan) OnboardingPlanView {
	v := OnboardingPlanView{ID: p.ID, Hash: p.Hash, Title: p.Title, Template: p.Template, TemplateVersion: p.TemplateVersion, Ticket: p.Ticket,
		Technician: p.Technician, CloudAccount: p.CloudAccount, DC: p.DC, Preview: p.Preview, Checks: p.Checks, AD: view(p.AD), Steps: p.Steps,
		OnPremisesOnly: p.OnPremisesOnly, UsageLocation: p.UsageLocation, Licenses: p.Licenses, CloudGroups: p.CloudGroups,
		MailboxModel: string(p.MailboxModel), RemoteRoutingAddress: p.RemoteRoutingAddress, Manager: p.Manager, Blocked: p.Blocked, Tier0: p.Tier0}
	if v.Licenses == nil {
		v.Licenses = []onboarding.LicensePlan{}
	}
	if v.CloudGroups == nil {
		v.CloudGroups = []onboarding.GroupPlan{}
	}
	if v.Steps == nil {
		v.Steps = []onboarding.PlanStep{}
	}
	return v
}

// onboardingDeps are the signed-in technician's connections for checks,
// plans and job steps. It does not count as activity (no Touch), so a long
// job does not keep an idle session unlocked: a step that needs a locked
// session fails, and Continue runs it after the unlock.
func (s *Service) onboardingDeps() (onboarding.Deps, error) {
	b := s.backend()
	w, err := b.Writer()
	if err != nil {
		return onboarding.Deps{}, err
	}
	d := onboarding.Deps{AD: w, Scope: b.SyncScope()}
	if cw, err := b.CloudWriter(); err != nil {
		d.CloudNote = sentence(err.Error())
	} else {
		d.Cloud = cw
	}
	if sy, err := b.Syncer(); err != nil {
		d.SyncNote = sentence(err.Error())
	} else {
		d.Syncer = sy
	}
	if mb, err := b.Mailboxer(); err != nil {
		d.MailboxNote = sentence(err.Error())
	} else {
		d.Mailbox = mb
	}
	return d, nil
}

func sentence(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

func (s *Service) onboardingTemplate(name string) (template.Template, error) {
	t, err := s.template(name)
	if err != nil {
		return t, err
	}
	if t.Class != "" && !strings.EqualFold(t.Class, "user") {
		return t, errors.New("onboarding needs a user template")
	}
	return t, nil
}

// OnboardingChecks runs the hybrid-ready checks for a filled form (runbook
// R10, R12, R13). Nothing is written.
func (s *Service) OnboardingChecks(name string, form map[string]string) (onboarding.CheckReport, error) {
	if _, err := s.writer(); err != nil {
		return onboarding.CheckReport{}, err
	}
	t, err := s.onboardingTemplate(name)
	if err != nil {
		return onboarding.CheckReport{}, err
	}
	d, err := s.onboardingDeps()
	if err != nil {
		return onboarding.CheckReport{}, err
	}
	ctx, cancel := s.ctx()
	defer cancel()
	return onboarding.Checks(ctx, d, t, template.Form(form))
}

// OnboardingPlan builds the whole job for review and keeps it for
// StartOnboarding. Nothing is written.
func (s *Service) OnboardingPlan(name string, form map[string]string, ticket string) (OnboardingPlanView, error) {
	if _, err := s.writer(); err != nil {
		return OnboardingPlanView{}, err
	}
	t, err := s.onboardingTemplate(name)
	if err != nil {
		return OnboardingPlanView{}, err
	}
	d, err := s.onboardingDeps()
	if err != nil {
		return OnboardingPlanView{}, err
	}
	ctx, cancel := s.ctx()
	defer cancel()
	p, err := onboarding.Plan(ctx, d, t, template.Form(form), ticket, s.cfg.Onboarding)
	if err != nil {
		return OnboardingPlanView{}, err
	}
	s.keepStart(p)
	return onboardingView(p), nil
}

func (s *Service) keepStart(p onboarding.OnboardingPlan) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starts[p.ID] = p
	s.startOrder = append(s.startOrder, p.ID)
	for len(s.startOrder) > 20 {
		delete(s.starts, s.startOrder[0])
		s.startOrder = s.startOrder[1:]
	}
}

// StartOnboarding starts a reviewed onboarding plan as a job. hash is the
// plan hash the technician reviewed; confirmTier0 is the second
// confirmation a Tier 0 plan needs.
func (s *Service) StartOnboarding(planID, hash string, confirmTier0 bool) (JobView, error) {
	w, err := s.writer()
	if err != nil {
		return JobView{}, err
	}
	s.mu.Lock()
	p, ok := s.starts[planID]
	if ok {
		delete(s.starts, planID)
	}
	s.mu.Unlock()
	if !ok {
		return JobView{}, errors.New("this plan is no longer available; build it again")
	}
	st := s.backend().Status()
	j, err := onboarding.Run(s.jobs, s.onboardingDeps, p, onboarding.RunOptions{Log: s.log, ReviewedHash: hash, ConfirmTier0: confirmTier0,
		Requester: st.Account, Method: st.Method, Device: s.cfg.Device, Options: s.cfg.Onboarding})
	if err != nil {
		s.keepStart(p) // nothing ran: the plan can still be started
		return JobView{}, err
	}
	return s.viewFor(j, w.Identity()), nil
}

// viewFor builds the view and, for the technician who started the job, adds
// the temporary password once.
func (s *Service) viewFor(j workflow.Job, identity string) JobView {
	v := jobView(j)
	if strings.EqualFold(identity, j.Technician) {
		v.Password = s.jobs.TakeSecret(j.ID)
	}
	return v
}

// session returns the signed-in account without counting as activity, so
// polling a job does not keep an idle session unlocked.
func (s *Service) session() (string, error) {
	w, err := s.backend().Writer()
	if err != nil {
		return "", err
	}
	return w.Identity(), nil
}

// Job returns one job for polling.
func (s *Service) Job(id string) (JobView, error) {
	who, err := s.session()
	if err != nil {
		return JobView{}, err
	}
	j, ok := s.jobs.Snapshot(id)
	if !ok {
		return JobView{}, errors.New("this job is no longer in the list; its steps are in the change record")
	}
	return s.viewFor(j, who), nil
}

// ContinueJob re-checks a waiting or failed job and runs only what is still
// to do.
func (s *Service) ContinueJob(id string) (JobView, error) {
	if _, err := s.writer(); err != nil {
		return JobView{}, err
	}
	who, _ := s.session()
	j, err := s.jobs.Continue(id)
	if err != nil {
		return JobView{}, err
	}
	return s.viewFor(j, who), nil
}

// Jobs lists the jobs of this console session, newest first, without
// passwords. Empty while signed out or locked.
func (s *Service) Jobs() []JobView {
	out := []JobView{}
	if _, err := s.session(); err != nil {
		return out
	}
	for _, j := range s.jobs.List() {
		out = append(out, jobView(j))
	}
	return out
}

// StarterSheet returns the finished job's starter sheet for the manager
// (runbook R14). It never holds the password.
func (s *Service) StarterSheet(jobID string) (onboarding.StarterSheet, error) {
	if _, err := s.session(); err != nil {
		return onboarding.StarterSheet{}, err
	}
	j, ok := s.jobs.Snapshot(jobID)
	if !ok {
		return onboarding.StarterSheet{}, errors.New("this job is no longer in the list")
	}
	step, _ := j.Step("sheet")
	sheet, ok := step.Output.(onboarding.StarterSheet)
	if !ok {
		return onboarding.StarterSheet{}, errors.New("the starter sheet is ready when the job has finished")
	}
	return sheet, nil
}
