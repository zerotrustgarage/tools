// Package workflow runs jobs (design 8.1, 8.2a): an ordered list of steps,
// each a function over state the caller keeps, run one after another in a
// goroutine. Each step's start and outcome is written to the change record
// with the job, the plan hash, the technician, the DC, the system and the
// result. A step may report that it is waiting for something (a cloud user
// to appear after a sync); the runner polls it until it succeeds or its
// deadline passes, and then leaves the job waiting with Continue available.
// Onboarding (D4) is the first user; offboarding (D5) reuses it.
package workflow

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/zerotrustgarage/tools/directory/engine/record"
)

// State of a job.
type State string

const (
	JobRunning State = "running"
	JobDone    State = "done"
	JobFailed  State = "failed"
	// JobWaiting: a step is still waiting after its deadline; Continue
	// checks it again and runs the rest.
	JobWaiting State = "waiting"
)

// StepState is the state of one step.
type StepState string

const (
	StepPending StepState = "pending"
	StepRunning StepState = "running"
	StepDone    StepState = "done"
	StepFailed  StepState = "failed"
	StepSkipped StepState = "skipped"
	StepWaiting StepState = "waiting"
)

// Systems a step runs on, as the plan and the record name them.
const (
	SystemAD       = "Active Directory"
	SystemExchange = "Exchange"
	SystemSync     = "Directory sync"
	SystemM365     = "Microsoft 365"
	SystemZTG      = "ZTG Directory"
)

// Step is one step of a job as the console shows it.
type Step struct {
	ID       string     `json:"id"`
	Title    string     `json:"title"`
	System   string     `json:"system"`
	Identity string     `json:"identity,omitempty"` // the account the step runs as
	Target   string     `json:"target,omitempty"`   // the object it acts on
	State    StepState  `json:"state"`
	Detail   string     `json:"detail,omitempty"`
	Error    string     `json:"error,omitempty"`
	Started  *time.Time `json:"started,omitempty"`
	Finished *time.Time `json:"finished,omitempty"`
	Attempts int        `json:"attempts,omitempty"`
	// NextCheck and Deadline are set while a waiting step is polled.
	NextCheck *time.Time `json:"nextCheck,omitempty"`
	Deadline  *time.Time `json:"deadline,omitempty"`
	// Output is what a step produced for the console (for example the
	// starter sheet). It is never a secret.
	Output any `json:"output,omitempty"`
}

// Job is a snapshot of one job.
type Job struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	Title      string     `json:"title"`
	Ticket     string     `json:"ticket,omitempty"`
	Technician string     `json:"technician"`
	Requester  string     `json:"requester,omitempty"`
	DC         string     `json:"dc,omitempty"`
	PlanHash   string     `json:"planHash"`
	Started    time.Time  `json:"started"`
	Finished   *time.Time `json:"finished,omitempty"`
	State      State      `json:"state"`
	Error      string     `json:"error,omitempty"`
	Steps      []Step     `json:"steps"`
	// Running is true while the job's goroutine runs (a waiting step that
	// is still being polled leaves the job running).
	Running bool `json:"running"`
}

// Step returns the step with id.
func (j Job) Step(id string) (Step, bool) {
	for _, s := range j.Steps {
		if s.ID == id {
			return s, true
		}
	}
	return Step{}, false
}

// CanContinue reports whether Continue would run the job again.
func (j Job) CanContinue() bool { return !j.Running && (j.State == JobFailed || j.State == JobWaiting) }

// Outcome is what a step reports. An error from the step is a failure.
type Outcome struct {
	// State is StepDone (the default when empty), StepSkipped or StepWaiting.
	State  StepState
	Detail string
	Output any
	// Secret is a one-time value for the technician (a temporary password).
	// It is held in memory until TakeSecret returns it once, and never
	// recorded or put in a snapshot. It is kept even when the step also
	// returns an error, so a password set before a later failure is not lost.
	Secret string
	// Retry and Wait apply to StepWaiting: check again every Retry until
	// Wait has passed since the step first waited. Wait zero stops at once.
	Retry time.Duration
	Wait  time.Duration
}

// Done is a finished step.
func Done(detail string) Outcome { return Outcome{State: StepDone, Detail: detail} }

// Skipped is a step that had nothing to do.
func Skipped(detail string) Outcome { return Outcome{State: StepSkipped, Detail: detail} }

// Waiting asks the runner to check again every retry for up to wait.
func Waiting(detail string, retry, wait time.Duration) Outcome {
	return Outcome{State: StepWaiting, Detail: detail, Retry: retry, Wait: wait}
}

// Def defines one step.
type Def struct {
	ID       string
	Title    string
	System   string
	Identity string
	Target   string
	// Timeout bounds one attempt; zero means 5 minutes.
	Timeout time.Duration
	Run     func(ctx context.Context) (Outcome, error)
}

// Spec defines a job.
type Spec struct {
	// ID is the job ID (for onboarding, the plan ID); empty generates one.
	ID         string
	Kind       string
	Title      string
	Ticket     string
	Technician string
	Requester  string
	DC         string
	PlanHash   string
	Method     string
	Device     string
	Steps      []Def
}

// Clock is the runner's time source; tests inject one.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now().UTC() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Options configure a Runner.
type Options struct {
	// Log receives every step's start and outcome; required.
	Log *record.Log
	// Clock defaults to the wall clock.
	Clock Clock
	// MaxJobs is how many jobs are kept; zero means 20. The oldest jobs that
	// are not running are forgotten first (their records stay).
	MaxJobs int
}

// DefaultRetry is the poll interval when a waiting step names none.
const DefaultRetry = 15 * time.Second

// ErrCancelled is a step's error when the job was cancelled.
var ErrCancelled = errors.New("cancelled by the technician")

// Runner runs and keeps jobs. Its methods are safe for concurrent use.
type Runner struct {
	mu    sync.Mutex
	o     Options
	jobs  map[string]*job
	order []string
}

type job struct {
	j       Job
	spec    Spec
	secret  string
	cancel  context.CancelFunc
	done    chan struct{}
	stopped bool // Cancel was called while running
}

// NewRunner returns a runner.
func NewRunner(o Options) *Runner {
	if o.Clock == nil {
		o.Clock = realClock{}
	}
	if o.MaxJobs <= 0 {
		o.MaxJobs = 20
	}
	return &Runner{o: o, jobs: map[string]*job{}}
}

// Start validates spec and runs it in a goroutine. The returned snapshot is
// taken before the first step starts.
func (r *Runner) Start(spec Spec) (Job, error) {
	if r.o.Log == nil {
		return Job{}, errors.New("a change record is required before a job runs")
	}
	if len(spec.Steps) == 0 {
		return Job{}, errors.New("the job has no steps")
	}
	seen := map[string]bool{}
	for _, d := range spec.Steps {
		if d.ID == "" || seen[d.ID] || d.Run == nil {
			return Job{}, fmt.Errorf("step %q is empty, repeated or has nothing to run", d.ID)
		}
		seen[d.ID] = true
	}
	if spec.ID == "" {
		spec.ID = newID()
	}
	now := r.o.Clock.Now()
	j := Job{ID: spec.ID, Kind: spec.Kind, Title: spec.Title, Ticket: spec.Ticket, Technician: spec.Technician, Requester: spec.Requester,
		DC: spec.DC, PlanHash: spec.PlanHash, Started: now, State: JobRunning, Running: true}
	for _, d := range spec.Steps {
		j.Steps = append(j.Steps, Step{ID: d.ID, Title: d.Title, System: d.System, Identity: d.Identity, Target: d.Target, State: StepPending})
	}
	r.mu.Lock()
	if _, ok := r.jobs[spec.ID]; ok {
		r.mu.Unlock()
		return Job{}, errors.New("this job has already been started")
	}
	if err := r.makeRoomLocked(); err != nil {
		r.mu.Unlock()
		return Job{}, err
	}
	jb := &job{j: j, spec: spec}
	r.jobs[spec.ID] = jb
	r.order = append(r.order, spec.ID)
	if _, err := r.o.Log.Append(r.jobEntry(jb, "started", "")); err != nil {
		delete(r.jobs, spec.ID)
		r.order = r.order[:len(r.order)-1]
		r.mu.Unlock()
		return Job{}, fmt.Errorf("the change record could not be written, so nothing was run: %w", err)
	}
	r.launchLocked(jb, 0)
	snap := snapshot(jb)
	r.mu.Unlock()
	return snap, nil
}

func (r *Runner) makeRoomLocked() error {
	for len(r.jobs) >= r.o.MaxJobs {
		evicted := false
		for i, id := range r.order {
			if jb := r.jobs[id]; jb != nil && !jb.j.Running {
				delete(r.jobs, id)
				r.order = append(r.order[:i:i], r.order[i+1:]...)
				evicted = true
				break
			}
		}
		if !evicted {
			return fmt.Errorf("%d jobs are running; wait for one to finish", len(r.jobs))
		}
	}
	return nil
}

func (r *Runner) launchLocked(jb *job, from int) {
	ctx, cancel := context.WithCancel(context.Background())
	jb.cancel, jb.done, jb.stopped = cancel, make(chan struct{}), false
	jb.j.Running, jb.j.State, jb.j.Error, jb.j.Finished = true, JobRunning, "", nil
	go r.run(ctx, jb, from)
}

// Snapshot returns a copy of the job.
func (r *Runner) Snapshot(id string) (Job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	jb, ok := r.jobs[id]
	if !ok {
		return Job{}, false
	}
	return snapshot(jb), true
}

// List returns every kept job, newest first.
func (r *Runner) List() []Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Job, 0, len(r.order))
	for i := len(r.order) - 1; i >= 0; i-- {
		if jb, ok := r.jobs[r.order[i]]; ok {
			out = append(out, snapshot(jb))
		}
	}
	return out
}

// TakeSecret returns the job's one-time value once and forgets it.
func (r *Runner) TakeSecret(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	jb, ok := r.jobs[id]
	if !ok {
		return ""
	}
	s := jb.secret
	jb.secret = ""
	return s
}

// Continue runs the job again from its first step that is neither done nor
// skipped. The job must be failed or waiting and not running.
func (r *Runner) Continue(id string) (Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	jb, ok := r.jobs[id]
	switch {
	case !ok:
		return Job{}, errors.New("this job is no longer in the list")
	case jb.j.Running:
		return snapshot(jb), errors.New("the job is still running")
	case jb.j.State == JobDone:
		return snapshot(jb), errors.New("the job has finished; there is nothing to continue")
	}
	from := len(jb.j.Steps)
	for i, s := range jb.j.Steps {
		if s.State != StepDone && s.State != StepSkipped {
			from = i
			break
		}
	}
	for i := from; i < len(jb.j.Steps); i++ {
		s := &jb.j.Steps[i]
		s.State, s.Detail, s.Error, s.Started, s.Finished, s.NextCheck, s.Deadline, s.Attempts = StepPending, "", "", nil, nil, nil, nil, 0
	}
	if _, err := r.o.Log.Append(r.jobEntry(jb, "continued", "")); err != nil {
		return snapshot(jb), fmt.Errorf("the change record could not be written, so nothing was run: %w", err)
	}
	r.launchLocked(jb, from)
	return snapshot(jb), nil
}

// Cancel stops a running job at its next check (the current call is
// cancelled through its context), or marks a waiting job failed.
func (r *Runner) Cancel(id string) (Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	jb, ok := r.jobs[id]
	switch {
	case !ok:
		return Job{}, errors.New("this job is no longer in the list")
	case jb.j.Running:
		jb.stopped = true
		jb.cancel()
		return snapshot(jb), nil
	case jb.j.State == JobWaiting:
		now := r.o.Clock.Now()
		for i := range jb.j.Steps {
			if s := &jb.j.Steps[i]; s.State == StepWaiting {
				s.State, s.Error, s.Finished, s.NextCheck = StepFailed, "Cancelled by the technician", &now, nil
				_, _ = r.o.Log.Append(r.stepEntry(jb, i, string(StepFailed), "", s.Error))
			}
		}
		jb.j.State, jb.j.Error = JobFailed, "Cancelled by the technician"
		_, _ = r.o.Log.Append(r.jobEntry(jb, "cancelled", ""))
		return snapshot(jb), nil
	}
	return snapshot(jb), errors.New("the job is not running")
}

// Wait blocks until the job's goroutine has stopped (done, failed or
// waiting) or ctx ends, and returns the snapshot.
func (r *Runner) Wait(ctx context.Context, id string) (Job, error) {
	r.mu.Lock()
	jb, ok := r.jobs[id]
	var done chan struct{}
	if ok {
		done = jb.done
	}
	r.mu.Unlock()
	if !ok {
		return Job{}, errors.New("this job is no longer in the list")
	}
	select {
	case <-done:
	case <-ctx.Done():
		return Job{}, ctx.Err()
	}
	j, _ := r.Snapshot(id)
	return j, nil
}

// Reset cancels every running job and forgets every job and secret (at
// sign-out). Records already written stay.
func (r *Runner) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, jb := range r.jobs {
		if jb.j.Running {
			jb.stopped = true
			jb.cancel()
		}
		jb.secret = ""
	}
	r.jobs, r.order = map[string]*job{}, nil
}

func (r *Runner) run(ctx context.Context, jb *job, from int) {
	defer func() {
		r.mu.Lock()
		jb.j.Running = false
		jb.cancel()
		close(jb.done)
		r.mu.Unlock()
	}()
	for i := from; i < len(jb.spec.Steps); i++ {
		def := jb.spec.Steps[i]
		r.mu.Lock()
		if s := jb.j.Steps[i]; s.State == StepDone || s.State == StepSkipped {
			r.mu.Unlock()
			continue
		}
		now := r.o.Clock.Now()
		jb.j.Steps[i].State, jb.j.Steps[i].Started = StepRunning, &now
		_, err := r.o.Log.Append(r.stepEntry(jb, i, "started", "", ""))
		if err != nil {
			msg := "the change record could not be written, so this step did not run: " + err.Error()
			r.finishLocked(jb, i, StepFailed, "", msg)
			r.endLocked(jb, JobFailed, stepError(def, msg))
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()

		out, err := r.attempts(ctx, jb, i, def)

		r.mu.Lock()
		if out.Secret != "" {
			jb.secret = out.Secret // also when the step failed after setting it
		}
		if err != nil {
			msg := err.Error()
			if ctx.Err() != nil && jb.stopped {
				msg = "Cancelled by the technician"
			}
			r.finishLocked(jb, i, StepFailed, out.Detail, msg)
			_, _ = r.o.Log.Append(r.stepEntry(jb, i, string(StepFailed), out.Detail, msg))
			r.endLocked(jb, JobFailed, stepError(def, msg))
			r.mu.Unlock()
			return
		}
		if out.Output != nil {
			jb.j.Steps[i].Output = out.Output
		}
		state := out.State
		if state == "" {
			state = StepDone
		}
		r.finishLocked(jb, i, state, out.Detail, "")
		if state == StepWaiting {
			jb.j.Steps[i].Finished = nil
		}
		if _, err := r.o.Log.Append(r.stepEntry(jb, i, string(state), out.Detail, "")); err != nil {
			msg := fmt.Sprintf("the step ran (%s) but its record could not be written; the remaining steps were stopped: %v", state, err)
			r.endLocked(jb, JobFailed, msg)
			r.mu.Unlock()
			return
		}
		if state == StepWaiting {
			r.endLocked(jb, JobWaiting, fmt.Sprintf("%s: still waiting after the time allowed. Continue checks again and runs the remaining steps.", def.Title))
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
	}
	r.mu.Lock()
	r.endLocked(jb, JobDone, "")
	r.mu.Unlock()
}

// attempts runs one step, polling while it waits.
func (r *Runner) attempts(ctx context.Context, jb *job, i int, def Def) (Outcome, error) {
	var deadline time.Time
	timeout := def.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	for {
		if err := ctx.Err(); err != nil {
			return Outcome{}, ErrCancelled
		}
		actx, cancel := context.WithTimeout(ctx, timeout)
		out, err := safeRun(actx, def)
		cancel()
		r.mu.Lock()
		jb.j.Steps[i].Attempts++
		r.mu.Unlock()
		if ctx.Err() != nil {
			return out, ErrCancelled
		}
		if err != nil {
			return out, err
		}
		if out.State != StepWaiting {
			return out, nil
		}
		now := r.o.Clock.Now()
		if deadline.IsZero() {
			deadline = now.Add(out.Wait)
		}
		if out.Wait <= 0 || !now.Before(deadline) {
			return out, nil
		}
		retry := out.Retry
		if retry <= 0 {
			retry = DefaultRetry
		}
		if now.Add(retry).After(deadline) {
			retry = deadline.Sub(now)
		}
		next, dl := now.Add(retry), deadline
		r.mu.Lock()
		s := &jb.j.Steps[i]
		s.State, s.Detail, s.NextCheck, s.Deadline = StepWaiting, out.Detail, &next, &dl
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return out, ErrCancelled
		case <-r.o.Clock.After(retry):
		}
		r.mu.Lock()
		jb.j.Steps[i].State, jb.j.Steps[i].NextCheck = StepRunning, nil
		r.mu.Unlock()
	}
}

// safeRun turns a panic in a step into a failure, so one bad step cannot
// take the console down with a job half done.
func safeRun(ctx context.Context, def Def) (out Outcome, err error) {
	defer func() {
		if p := recover(); p != nil {
			out, err = Outcome{}, fmt.Errorf("the step stopped unexpectedly: %v", p)
		}
	}()
	return def.Run(ctx)
}

func (r *Runner) finishLocked(jb *job, i int, state StepState, detail, errText string) {
	now := r.o.Clock.Now()
	s := &jb.j.Steps[i]
	s.State, s.Error, s.Finished, s.NextCheck = state, errText, &now, nil
	if detail != "" || state != StepFailed {
		s.Detail = detail
	}
}

func (r *Runner) endLocked(jb *job, state State, errText string) {
	now := r.o.Clock.Now()
	jb.j.State, jb.j.Error, jb.j.Finished = state, errText, &now
	result := map[State]string{JobDone: "finished", JobFailed: "stopped", JobWaiting: "waiting"}[state]
	_, _ = r.o.Log.Append(r.jobEntry(jb, result, errText))
}

func stepError(def Def, msg string) string { return def.Title + " failed: " + msg }

func (r *Runner) base(jb *job) record.Entry {
	s := jb.spec
	return record.Entry{Kind: record.KindJob, Job: s.ID, PlanHash: s.PlanHash, Requester: firstNonEmpty(s.Requester, s.Technician),
		Technician: s.Technician, DC: s.DC, Method: s.Method, Device: s.Device, Ticket: s.Ticket}
}

func (r *Runner) jobEntry(jb *job, result, errText string) record.Entry {
	e := r.base(jb)
	e.Change, e.Result, e.Error, e.System, e.Actor = jb.spec.Kind, result, errText, SystemZTG, jb.spec.Technician
	e.Note = fmt.Sprintf("%s (%d steps)", jb.spec.Title, len(jb.spec.Steps))
	return e
}

func (r *Runner) stepEntry(jb *job, i int, result, detail, errText string) record.Entry {
	def := jb.spec.Steps[i]
	e := r.base(jb)
	e.Step, e.Change, e.DN, e.Result, e.Error, e.System, e.Actor = i+1, def.ID, def.Target, result, errText, def.System, def.Identity
	e.Note = def.Title
	if detail = strings.TrimSpace(detail); detail != "" {
		e.Note += ": " + detail
	}
	return e
}

func snapshot(jb *job) Job {
	j := jb.j
	j.Steps = append([]Step(nil), jb.j.Steps...)
	return j
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
