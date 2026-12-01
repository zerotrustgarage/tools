package workflow

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zerotrustgarage/tools/directory/engine/record"
)

var start = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func newRunner(t *testing.T) (*Runner, *FakeClock, string) {
	t.Helper()
	dir := t.TempDir()
	clock := NewFakeClock(start)
	l, err := record.Open(dir, "test", clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	return NewRunner(Options{Log: l, Clock: clock, MaxJobs: 3}), clock, dir
}

func wait(t *testing.T, r *Runner, id string) Job {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	j, err := r.Wait(ctx, id)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	return j
}

func states(j Job) string {
	var s []string
	for _, st := range j.Steps {
		s = append(s, string(st.State))
	}
	return strings.Join(s, ",")
}

func spec(id string, steps ...Def) Spec {
	return Spec{ID: id, Kind: "test", Title: "Test job", Ticket: "T-1", Technician: `LAB\tech`, DC: "dc01", PlanHash: "h1", Steps: steps}
}

func step(id, system string, run func(context.Context) (Outcome, error)) Def {
	return Def{ID: id, Title: "Step " + id, System: system, Identity: `LAB\tech`, Target: "CN=X", Run: run}
}

func TestRunRecordsEveryStepAndKeepsSecretOutOfSnapshot(t *testing.T) {
	r, _, dir := newRunner(t)
	j, err := r.Start(spec("job1",
		step("a", SystemAD, func(context.Context) (Outcome, error) {
			return Outcome{Detail: "created", Secret: "Kx7m-Pq2r-Ft9w-Lz3c"}, nil
		}),
		step("b", SystemExchange, func(context.Context) (Outcome, error) { return Skipped("model A"), nil }),
		step("c", SystemZTG, func(context.Context) (Outcome, error) {
			return Outcome{Detail: "sheet", Output: map[string]string{"name": "Quinn"}}, nil
		}),
	))
	if err != nil || j.State != JobRunning {
		t.Fatalf("start: %+v %v", j, err)
	}
	j = wait(t, r, "job1")
	if j.State != JobDone || states(j) != "done,skipped,done" || j.Finished == nil || j.Running {
		t.Fatalf("job: %+v", j)
	}
	if s, _ := j.Step("c"); s.Output == nil {
		t.Fatal("output lost")
	}
	if r.TakeSecret("job1") != "Kx7m-Pq2r-Ft9w-Lz3c" || r.TakeSecret("job1") != "" {
		t.Fatal("secret is not returned exactly once")
	}
	entries, err := record.Read(dir, record.Filter{Job: "job1"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		if strings.Contains(e.Note, "Kx7m") || strings.Contains(e.Error, "Kx7m") {
			t.Fatal("secret recorded")
		}
		if e.Kind != record.KindJob || e.PlanHash != "h1" || e.Technician != `LAB\tech` || e.DC != "dc01" || e.Ticket != "T-1" {
			t.Fatalf("entry fields: %+v", e)
		}
		got = append(got, e.Change+":"+e.Result+":"+e.System)
	}
	want := "test:started:ZTG Directory,a:started:Active Directory,a:done:Active Directory,b:started:Exchange,b:skipped:Exchange," +
		"c:started:ZTG Directory,c:done:ZTG Directory,test:finished:ZTG Directory"
	if strings.Join(got, ",") != want {
		t.Fatalf("records:\n%s\nwant\n%s", strings.Join(got, ","), want)
	}
	if probs, _ := record.Verify(dir); len(probs) != 0 {
		t.Fatalf("chain: %v", probs)
	}
}

func TestFailureStopsAndContinueReRunsFromFailedStep(t *testing.T) {
	r, _, _ := newRunner(t)
	var aRuns, bRuns int32
	fail := atomic.Bool{}
	fail.Store(true)
	r.Start(spec("job2",
		step("a", SystemAD, func(context.Context) (Outcome, error) { atomic.AddInt32(&aRuns, 1); return Done(""), nil }),
		step("b", SystemM365, func(context.Context) (Outcome, error) {
			atomic.AddInt32(&bRuns, 1)
			if fail.Load() {
				return Outcome{}, errors.New("Graph refused")
			}
			return Done("ok"), nil
		}),
		step("c", SystemM365, func(context.Context) (Outcome, error) { return Done(""), nil }),
	))
	j := wait(t, r, "job2")
	if j.State != JobFailed || states(j) != "done,failed,pending" || !strings.Contains(j.Error, "Graph refused") || !j.CanContinue() {
		t.Fatalf("failed job: %+v", j)
	}
	fail.Store(false)
	if _, err := r.Continue("job2"); err != nil {
		t.Fatal(err)
	}
	j = wait(t, r, "job2")
	if j.State != JobDone || states(j) != "done,done,done" || aRuns != 1 || bRuns != 2 {
		t.Fatalf("continued: %+v a=%d b=%d", j, aRuns, bRuns)
	}
	if _, err := r.Continue("job2"); err == nil {
		t.Fatal("continued a finished job")
	}
}

func TestWaitingStepPollsUntilItSucceeds(t *testing.T) {
	r, clock, _ := newRunner(t)
	var checks int32
	r.Start(spec("job3", step("wait", SystemM365, func(context.Context) (Outcome, error) {
		if atomic.AddInt32(&checks, 1) < 3 {
			return Waiting("not there yet", 15*time.Second, 10*time.Minute), nil
		}
		return Done("found"), nil
	})))
	for i := 0; i < 2; i++ {
		if !clock.BlockUntil(1, 5*time.Second) {
			t.Fatal("runner is not polling")
		}
		j, _ := r.Snapshot("job3")
		if j.State != JobRunning || j.Steps[0].State != StepWaiting || j.Steps[0].NextCheck == nil || j.Steps[0].Deadline == nil {
			t.Fatalf("while polling: %+v", j.Steps[0])
		}
		clock.Advance(15 * time.Second)
	}
	j := wait(t, r, "job3")
	if j.State != JobDone || j.Steps[0].Detail != "found" || j.Steps[0].Attempts != 3 {
		t.Fatalf("after polling: %+v", j)
	}
}

func TestWaitingPastDeadlineLeavesJobWaitingThenContinue(t *testing.T) {
	r, clock, dir := newRunner(t)
	found := atomic.Bool{}
	var after int32
	r.Start(spec("job4",
		step("wait", SystemM365, func(context.Context) (Outcome, error) {
			if found.Load() {
				return Done("found"), nil
			}
			return Waiting("not there yet", 15*time.Second, time.Minute), nil
		}),
		step("after", SystemM365, func(context.Context) (Outcome, error) { atomic.AddInt32(&after, 1); return Done(""), nil }),
	))
	// 60 s of 15 s polls: checks at 0, 15, 30, 45 and the last at 60.
	for i := 0; i < 4; i++ {
		if !clock.BlockUntil(1, 5*time.Second) {
			t.Fatalf("poll %d did not happen", i)
		}
		clock.Advance(15 * time.Second)
	}
	j := wait(t, r, "job4")
	if j.State != JobWaiting || states(j) != "waiting,pending" || j.Steps[0].Attempts != 5 || !j.CanContinue() || after != 0 {
		t.Fatalf("waiting job: %+v", j)
	}
	found.Store(true)
	if _, err := r.Continue("job4"); err != nil {
		t.Fatal(err)
	}
	j = wait(t, r, "job4")
	if j.State != JobDone || states(j) != "done,done" || after != 1 {
		t.Fatalf("continued: %+v", j)
	}
	entries, _ := record.Read(dir, record.Filter{Job: "job4"})
	var results []string
	for _, e := range entries {
		results = append(results, e.Change+":"+e.Result)
	}
	if !strings.Contains(strings.Join(results, ","), "wait:waiting,test:waiting,test:continued,wait:started,wait:done") {
		t.Fatalf("records: %v", results)
	}
}

func TestCancelStopsAPollingJob(t *testing.T) {
	r, clock, _ := newRunner(t)
	r.Start(spec("job5", step("wait", SystemM365, func(context.Context) (Outcome, error) {
		return Waiting("not there yet", 15*time.Second, 10*time.Minute), nil
	})))
	if !clock.BlockUntil(1, 5*time.Second) {
		t.Fatal("not polling")
	}
	if _, err := r.Cancel("job5"); err != nil {
		t.Fatal(err)
	}
	j := wait(t, r, "job5")
	if j.State != JobFailed || j.Steps[0].State != StepFailed || !strings.Contains(j.Steps[0].Error, "Cancelled") {
		t.Fatalf("cancelled: %+v", j)
	}
}

func TestCancelAWaitingJob(t *testing.T) {
	r, _, _ := newRunner(t)
	r.Start(spec("job6", step("wait", SystemM365, func(context.Context) (Outcome, error) {
		return Waiting("not there yet", 0, 0), nil // no polling: waiting at once
	})))
	if j := wait(t, r, "job6"); j.State != JobWaiting {
		t.Fatalf("not waiting: %+v", j)
	}
	j, err := r.Cancel("job6")
	if err != nil || j.State != JobFailed || j.Steps[0].State != StepFailed {
		t.Fatalf("cancel waiting: %+v %v", j, err)
	}
}

func TestPanicIsAFailureAndJobsAreCapped(t *testing.T) {
	r, _, _ := newRunner(t)
	r.Start(spec("p", step("x", SystemAD, func(context.Context) (Outcome, error) { panic("boom") })))
	if j := wait(t, r, "p"); j.State != JobFailed || !strings.Contains(j.Steps[0].Error, "boom") {
		t.Fatalf("panic: %+v", j)
	}
	if _, err := r.Start(spec("p", step("x", SystemAD, func(context.Context) (Outcome, error) { return Done(""), nil }))); err == nil {
		t.Fatal("started a job ID twice")
	}
	for _, id := range []string{"q", "r", "s"} {
		if _, err := r.Start(spec(id, step("x", SystemAD, func(context.Context) (Outcome, error) { return Done(""), nil }))); err != nil {
			t.Fatal(err)
		}
		wait(t, r, id)
	}
	if _, ok := r.Snapshot("p"); ok {
		t.Fatal("oldest job kept beyond the cap")
	}
	if l := r.List(); len(l) != 3 || l[0].ID != "s" {
		t.Fatalf("list: %+v", l)
	}
	if _, err := (NewRunner(Options{})).Start(spec("z", step("x", SystemAD, nil))); err == nil {
		t.Fatal("ran without a record")
	}
	r.Reset()
	if len(r.List()) != 0 {
		t.Fatal("reset kept jobs")
	}
}
