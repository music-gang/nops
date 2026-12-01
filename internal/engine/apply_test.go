package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/nomad/api"

	"github.com/music-gang/nops/internal/gitwatch"
	"github.com/music-gang/nops/internal/hooks"
	"github.com/music-gang/nops/internal/meta"
	"github.com/music-gang/nops/internal/nomadx"
	"github.com/music-gang/nops/internal/store"
)

// -- fake Hooks --------------------------------------------------------

// fakeHooks is an in-memory hooks.Runner: Run returns the fixture set for
// (deploymentID, phase), or a fixed Result{State: succeeded} if none was set.
type fakeHooks struct {
	mu      sync.Mutex
	results map[string]hooks.Result
	errs    map[string]error
	calls   []hooks.Request
	// at* are the same by position ("<deployment>:<phase>:<position>"), and win.
	resultsAt map[string]hooks.Result
	errsAt    map[string]error
}

func newFakeHooks() *fakeHooks {
	return &fakeHooks{results: map[string]hooks.Result{}, errs: map[string]error{}, resultsAt: map[string]hooks.Result{}, errsAt: map[string]error{}}
}

func hookKey(deploymentID, phase string) string { return deploymentID + ":" + phase }

func (f *fakeHooks) setResult(deploymentID, phase string, res hooks.Result) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results[hookKey(deploymentID, phase)] = res
}

func (f *fakeHooks) setErr(deploymentID, phase string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[hookKey(deploymentID, phase)] = err
}

func hookKeyAt(deploymentID, phase string, position int) string {
	return fmt.Sprintf("%s:%s:%d", deploymentID, phase, position)
}

func (f *fakeHooks) setResultAt(deploymentID, phase string, position int, res hooks.Result) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resultsAt[hookKeyAt(deploymentID, phase, position)] = res
}

func (f *fakeHooks) setErrAt(deploymentID, phase string, position int, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errsAt[hookKeyAt(deploymentID, phase, position)] = err
}

// order is the positions of the runs so far, "phase/position" each.
func (f *fakeHooks) order() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, fmt.Sprintf("%s/%d", c.Phase, c.Position))
	}
	return out
}

func (f *fakeHooks) Run(_ context.Context, req hooks.Request) (hooks.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	at := hookKeyAt(req.DeploymentID, req.Phase, req.Position)
	if err, ok := f.errsAt[at]; ok {
		return hooks.Result{}, err
	}
	if res, ok := f.resultsAt[at]; ok {
		return res, nil
	}
	key := hookKey(req.DeploymentID, req.Phase)
	if err, ok := f.errs[key]; ok {
		return hooks.Result{}, err
	}
	if res, ok := f.results[key]; ok {
		return res, nil
	}
	return hooks.Result{State: store.HookSucceeded}, nil
}

// -- harness helpers for apply ------------------------------------------

func (h *harness) step(d *store.Deployment) {
	h.t.Helper()
	h.engine.applyStep(context.Background(), d)
}

func (h *harness) get(id string) *store.Deployment {
	h.t.Helper()
	d, err := h.store.GetDeployment(context.Background(), id)
	if err != nil {
		h.t.Fatalf("GetDeployment(%s): %v", id, err)
	}
	return d
}

// createApplying creates a deployment for jobID directly in the store and
// drives it to applying, as detection would for an auto job with no pre-hook.
func (h *harness) createApplying(jobID string, job *api.Job, casIndex uint64) *store.Deployment {
	h.t.Helper()
	specJSON := mustMarshal(h.t, job)
	d := &store.Deployment{
		JobID: jobID, Namespace: testNamespace, CommitSHA: "c1", SpecHash: "hash-" + jobID,
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), PlanDiff: "", Policy: store.PolicyAuto, CASIndex: casIndex,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		h.t.Fatalf("CreateDeployment: %v", err)
	}
	if err := h.store.Transition(context.Background(), d.ID, store.StateApplying,
		store.Transition{From: store.StateDetected, Actor: "nops"}); err != nil {
		h.t.Fatalf("Transition to applying: %v", err)
	}
	return h.get(d.ID)
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// frozenFromSpec is what detection would freeze for a target spec: one hook
// per declared phase, each a plain hook job (see freezeHooks). Tests that
// create a deployment straight in the store use it so the hook steps find
// their hooks.
func frozenFromSpec(spec string) []store.DeploymentHook {
	var job api.Job
	if err := json.Unmarshal([]byte(spec), &job); err != nil {
		return nil
	}
	cfg := meta.ParseJob(&job)
	var out []store.DeploymentHook
	for _, ph := range []struct {
		phase string
		ids   []string
	}{{"pre", cfg.PreHooks}, {"post", cfg.PostHooks}} {
		for pos, id := range ph.ids {
			hj := hookJob(id)
			b, _ := json.Marshal(hj)
			hash, _ := specHash(hj)
			out = append(out, store.DeploymentHook{
				Phase: ph.phase, Position: pos, HookID: id, Revision: revisionID(id, hash),
				SpecHash: hash, JobSpec: string(b),
			})
		}
	}
	return out
}

// revisionOfPlainHook is the revision frozenFromSpec gives the hook id.
func revisionOfPlainHook(id string) string {
	hash, _ := specHash(hookJob(id))
	return revisionID(id, hash)
}

// errNomadCASConflict builds an error shaped like nomadx.RegisterCAS's own on
// a CAS conflict, for tests of the fake Nomad's registerErr fixture.
func errNomadCASConflict() error {
	return fmt.Errorf("register job web at index 0: %w: conflict", nomadx.ErrCASConflict)
}

// -- tests: stepDetected / nextAfterDecision ------------------------------

func TestStepDetectedRoutesToApplyingWithoutPreHook(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	specJSON := mustMarshal(t, job)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyAuto, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateApplying {
		t.Fatalf("state = %s, want applying", got.State)
	}
}

func TestStepDetectedRoutesToPreHookWhenDeclared(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", map[string]string{"nops_pre_hook": "web-migrate"})
	specJSON := mustMarshal(t, job)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyAuto, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StatePreHook {
		t.Fatalf("state = %s, want pre_hook", got.State)
	}
}

func TestStepDetectedWithCorruptJobSpecLogsAndDoesNotPanic(t *testing.T) {
	h := newHarness(t)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: `not json`, Policy: store.PolicyAuto, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}

	h.step(d) // must not panic

	got := h.get(d.ID)
	if got.State != store.StateDetected {
		t.Fatalf("state = %s, want unchanged (detected)", got.State)
	}
}

// -- tests: hooks ---------------------------------------------------------

func TestStepPreHookSucceededMovesToApplying(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", map[string]string{"nops_pre_hook": "web-migrate"})
	specJSON := mustMarshal(t, job)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyAuto, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Transition(context.Background(), d.ID, store.StatePreHook,
		store.Transition{From: store.StateDetected, Actor: "nops"}); err != nil {
		t.Fatal(err)
	}
	d = h.get(d.ID)
	h.hooks.setResult(d.ID, "pre", hooks.Result{State: store.HookSucceeded})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateApplying {
		t.Fatalf("state = %s, want applying", got.State)
	}
	if len(h.hooks.calls) != 1 || h.hooks.calls[0].HookJobID != revisionOfPlainHook("web-migrate") || h.hooks.calls[0].Phase != "pre" {
		t.Errorf("hook call = %+v", h.hooks.calls)
	}
}

func TestStepPreHookFailedFailsDeploymentAndNotifies(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", map[string]string{"nops_pre_hook": "web-migrate"})
	specJSON := mustMarshal(t, job)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyAuto, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Transition(context.Background(), d.ID, store.StatePreHook,
		store.Transition{From: store.StateDetected, Actor: "nops"}); err != nil {
		t.Fatal(err)
	}
	d = h.get(d.ID)
	h.hooks.setResult(d.ID, "pre", hooks.Result{State: store.HookFailed, Error: "exit code 1"})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
	for _, c := range h.nomad.registerCalls {
		if c.id == "web" {
			t.Errorf("a failed pre-hook must never register the job: %+v", h.nomad.registerCalls)
		}
	}
	h.notifier.waitFor(t, 1)
}

func TestStepPostHookTimedOutFails(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", map[string]string{"nops_post_hook": "web-smoke"})
	specJSON := mustMarshal(t, job)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyAuto, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	for _, to := range []store.State{store.StateApplying, store.StatePostHook} {
		if err := h.store.Transition(context.Background(), d.ID, to,
			store.Transition{From: h.get(d.ID).State, Actor: "nops"}); err != nil {
			t.Fatal(err)
		}
	}
	d = h.get(d.ID)
	h.hooks.setResult(d.ID, "post", hooks.Result{State: store.HookTimedOut, Error: "deadline exceeded"})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
}

func TestStepHookErrorRetriesNextCycle(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", map[string]string{"nops_pre_hook": "web-migrate"})
	specJSON := mustMarshal(t, job)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyAuto, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Transition(context.Background(), d.ID, store.StatePreHook,
		store.Transition{From: store.StateDetected, Actor: "nops"}); err != nil {
		t.Fatal(err)
	}
	d = h.get(d.ID)
	h.hooks.setErr(d.ID, "pre", errors.New("nomad unreachable"))

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StatePreHook {
		t.Fatalf("state = %s, want pre_hook unchanged after a hook error", got.State)
	}
}

// -- tests: register --------------------------------------------------

func TestStepRegisterSuccessRecordsAppliedIndex(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	h.nomad.setDrift("web", &api.JobDiff{Type: "Edited", ID: "web"})
	d := h.createApplying("web", job, 0)

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateApplying || got.AppliedIndex == 0 || got.EvalID == "" {
		t.Fatalf("deployment = %+v", got)
	}
	if len(h.nomad.registerCalls) != 1 || h.nomad.registerCalls[0].index != 0 {
		t.Errorf("register calls = %+v", h.nomad.registerCalls)
	}
}

func TestStepRegisterEmptyPlanCompletes(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	live := managed("web", "auto", nil)
	idx := uint64(5)
	live.JobModifyIndex = &idx
	h.nomad.setLive(live)
	// No drift set: fakeNomad.Plan defaults to {Type: "None"} for a job with
	// no fixture registered.
	d := h.createApplying("web", job, 5)

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateCompleted {
		t.Fatalf("state = %s, want completed", got.State)
	}
	if len(h.nomad.registerCalls) != 0 {
		t.Errorf("must not register on an empty plan: %+v", h.nomad.registerCalls)
	}
}

func TestStepRegisterCASConflictFails(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	h.nomad.setDrift("web", &api.JobDiff{Type: "Edited", ID: "web"})
	h.nomad.registerErr["web"] = errNomadCASConflict()
	d := h.createApplying("web", job, 0)

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
	h.notifier.waitFor(t, 1)
}

func TestStepRegisterAlreadyAppliedAfterCrashRecovers(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.createApplying("web", job, 0)

	// Simulate the register having already happened (a crash between it
	// succeeding and SetApplied): the live job now matches our spec exactly,
	// but at a different index than cas_index.
	live := managed("web", "auto", nil)
	idx := uint64(1)
	live.JobModifyIndex = &idx
	h.nomad.setLive(live)
	// No drift fixture for "web": Plan(job) against the live job returns
	// {Type: "None"}, i.e. our spec is already live.

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateApplying || got.AppliedIndex != 1 || got.EvalID != "" {
		t.Fatalf("deployment = %+v", got)
	}
	if len(h.nomad.registerCalls) != 0 {
		t.Errorf("must not register again: %+v", h.nomad.registerCalls)
	}
}

func TestStepRegisterRealConflictFails(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.createApplying("web", job, 0)

	// The live job moved to a different index AND still differs from our spec.
	live := managed("web", "auto", nil)
	idx := uint64(1)
	live.JobModifyIndex = &idx
	h.nomad.setLive(live)
	h.nomad.setDrift("web", &api.JobDiff{Type: "Edited", ID: "web"})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
}

// A Nomad error before the register goes through is retried until ApplyTimeout
// from the "-> applying" event, then fails the deployment: a namespace gone from
// Nomad, or a refused spec, would otherwise hold the job's active slot forever.
func TestStepRegisterNomadErrorRetriesThenFailsAtApplyTimeout(t *testing.T) {
	errNS := errors.New(`plan job web: Unexpected response code: 500 (job "web" is in nonexistent namespace "test")`)
	tests := []struct {
		name  string
		setup func(h *harness)
	}{
		{"get live job", func(h *harness) { h.nomad.jobErr["web"] = errNS }},
		{"plan at the saved index", func(h *harness) { h.nomad.planErr["web"] = errNS }},
		{"register", func(h *harness) {
			h.nomad.setDrift("web", &api.JobDiff{Type: "Edited", ID: "web"})
			h.nomad.registerErr["web"] = errNS
		}},
		{"plan after the live index moved", func(h *harness) {
			live := managed("web", "auto", nil)
			idx := uint64(7)
			live.JobModifyIndex = &idx
			h.nomad.setLive(live)
			h.nomad.planErr["web"] = errNS
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.engine.applyTimeout = time.Minute
			d := h.createApplying("web", managed("web", "auto", nil), 0)
			tc.setup(h)

			h.clock.Advance(30 * time.Second)
			h.step(d)
			if got := h.get(d.ID); got.State != store.StateApplying {
				t.Fatalf("before the timeout: state = %s, want applying (retried)", got.State)
			}
			if len(h.nomad.registerCalls) != 0 {
				t.Errorf("nothing must be registered: %+v", h.nomad.registerCalls)
			}

			h.clock.Advance(31 * time.Second)
			h.step(d)
			got := h.get(d.ID)
			if got.State != store.StateFailed {
				t.Fatalf("after the timeout: state = %s, want failed", got.State)
			}
			if !strings.Contains(got.Error, "could not register within 1m0s") || !strings.Contains(got.Error, "nonexistent namespace") {
				t.Errorf("error = %q, want the timeout and the Nomad error", got.Error)
			}
			h.notifier.waitFor(t, 1)
		})
	}
}

// The job's nops_apply_timeout bounds the register too.
func TestStepRegisterTimeoutOfTheJob(t *testing.T) {
	h := newHarness(t)
	h.engine.applyTimeout = time.Minute
	d := h.createApplying("web", managed("web", "auto", map[string]string{meta.KeyApplyTimeout: "2h"}), 0)
	h.nomad.planErr["web"] = errors.New("nomad is unreachable")

	h.clock.Advance(2 * time.Minute)
	h.step(d)
	if got := h.get(d.ID); got.State != store.StateApplying {
		t.Fatalf("past the configuration's timeout: state = %s, want applying", got.State)
	}

	h.clock.Advance(2 * time.Hour)
	h.step(h.get(d.ID))
	if got := h.get(d.ID); got.State != store.StateFailed || !strings.Contains(got.Error, "could not register within 2h0m0s") {
		t.Fatalf("past the job's timeout: state = %s (%q), want failed within 2h0m0s", got.State, got.Error)
	}
}

// A restart does not extend the bound: it counts from the stored event.
func TestStepRegisterTimeoutSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	h.engine.applyTimeout = time.Minute
	d := h.createApplying("web", managed("web", "auto", nil), 0)
	h.nomad.planErr["web"] = errors.New("nomad is unreachable")

	h.clock.Advance(2 * time.Minute)
	h.restart(h.hooks)
	h.step(d)

	if got := h.get(d.ID); got.State != store.StateFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
}

// -- tests: health ------------------------------------------------------

// runningLongAgo is when the tasks of a running allocation started in the
// tests that don't look at how long they have run: an hour before the
// harness clock starts, well past minRunning.
var runningLongAgo = time.Date(2026, 9, 24, 11, 0, 0, 0, time.UTC)

// runningFrom is the one task of an allocation, running since at.
func runningFrom(at time.Time) map[string]nomadx.Task {
	return map[string]nomadx.Task{"t": {State: "running", StartedAt: at}}
}

// applyingWithIndex creates jobID's deployment registered at appliedIndex, as
// job version 3.
func (h *harness) applyingWithIndex(jobID string, job *api.Job, appliedIndex uint64) *store.Deployment {
	h.t.Helper()
	d := h.createApplying(jobID, job, 0)
	if err := h.store.SetApplied(context.Background(), d.ID, appliedIndex, 3, "eval-1"); err != nil {
		h.t.Fatal(err)
	}
	return h.get(d.ID)
}

func TestStepHealthNomadDeploymentSuccessfulCompletes(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.applyingWithIndex("web", job, 9)
	h.nomad.setDeployment("web", &api.Deployment{ID: "dep-1", JobModifyIndex: 9, Status: api.DeploymentStatusSuccessful})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateCompleted {
		t.Fatalf("state = %s, want completed", got.State)
	}
}

func TestStepHealthNomadDeploymentFailedFails(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.applyingWithIndex("web", job, 9)
	h.nomad.setDeployment("web", &api.Deployment{
		ID: "dep-1", JobModifyIndex: 9, Status: api.DeploymentStatusFailed, StatusDescription: "progress deadline hit",
	})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
	h.notifier.waitFor(t, 1)
}

func TestStepHealthNomadDeploymentRunningWaits(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.applyingWithIndex("web", job, 9)
	h.nomad.setDeployment("web", &api.Deployment{ID: "dep-1", JobModifyIndex: 9, Status: api.DeploymentStatusRunning})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateApplying {
		t.Fatalf("state = %s, want still applying", got.State)
	}
}

// liveApplied sets fakeNomad's live job for jobID to a copy of job at the
// given modify index and version, as if it had already been applied: the
// allocations-path health tests need a live job to read Version from,
// without actually driving a register through stepRegister.
func (h *harness) liveApplied(jobID string, job *api.Job, modifyIndex, version uint64) {
	h.t.Helper()
	live, err := deepCopyJob(job)
	if err != nil {
		h.t.Fatal(err)
	}
	live.JobModifyIndex, live.Version = &modifyIndex, &version
	h.nomad.setLive(live)
}

func TestStepHealthAllocationsPathNoNomadDeployment(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.applyingWithIndex("web", job, 9)
	// No Nomad deployment tracks this job (e.g. batch): health falls back to
	// the allocations of the applied job version.
	h.liveApplied("web", job, 9, 3)
	h.nomad.setAllocs("web", nomadx.Alloc{ID: "a1", JobVersion: 3, ClientStatus: "running", Tasks: runningFrom(runningLongAgo)})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateCompleted {
		t.Fatalf("state = %s, want completed", got.State)
	}
}

// Without a Nomad deployment, a batch or sysbatch job is healthy only once its
// run is over: a running allocation can still fail. Any other job is healthy
// once it runs.
func TestStepHealthAllocationsPathWaitsForABatchRunToComplete(t *testing.T) {
	for _, tc := range []struct {
		jobType, status string
		want            store.State
	}{
		{api.JobTypeBatch, "running", store.StateApplying},
		{api.JobTypeBatch, "complete", store.StateCompleted},
		{api.JobTypeSysbatch, "running", store.StateApplying},
		{api.JobTypeSysbatch, "complete", store.StateCompleted},
		{api.JobTypeService, "running", store.StateCompleted},
		{api.JobTypeSystem, "running", store.StateCompleted},
	} {
		t.Run(tc.jobType+" "+tc.status, func(t *testing.T) {
			h := newHarness(t)
			job := managed("web", "auto", nil)
			job.Type = &tc.jobType
			d := h.applyingWithIndex("web", job, 9)
			h.liveApplied("web", job, 9, 3)
			h.nomad.setAllocs("web", nomadx.Alloc{ID: "a1", JobVersion: 3, ClientStatus: tc.status, Tasks: runningFrom(runningLongAgo), DesiredStatus: "run"})

			h.step(d)

			if got := h.get(d.ID); got.State != tc.want {
				t.Fatalf("state = %s, want %s", got.State, tc.want)
			}
		})
	}
}

// A batch or sysbatch job with nops_healthy = "running" is healthy once it
// runs, as a service job is; with "complete", once its run is over, as
// without the key.
func TestStepHealthOfABatchJobWithTheHealthyKey(t *testing.T) {
	for _, tc := range []struct {
		jobType, healthy, status string
		want                     store.State
	}{
		{api.JobTypeBatch, "running", "running", store.StateCompleted},
		{api.JobTypeBatch, "running", "complete", store.StateCompleted},
		{api.JobTypeSysbatch, "running", "running", store.StateCompleted},
		{api.JobTypeBatch, "complete", "running", store.StateApplying},
		{api.JobTypeBatch, "complete", "complete", store.StateCompleted},
	} {
		t.Run(tc.jobType+" "+tc.healthy+" "+tc.status, func(t *testing.T) {
			h := newHarness(t)
			job := managed("web", "auto", map[string]string{meta.KeyHealthy: tc.healthy})
			job.Type = &tc.jobType
			d := h.applyingWithIndex("web", job, 9)
			h.liveApplied("web", job, 9, 3)
			h.nomad.setAllocs("web", nomadx.Alloc{ID: "a1", JobVersion: 3, ClientStatus: tc.status, DesiredStatus: "run", Tasks: runningFrom(runningLongAgo)})

			h.step(d)

			if got := h.get(d.ID); got.State != tc.want {
				t.Fatalf("state = %s (%s), want %s", got.State, got.Error, tc.want)
			}
		})
	}
}

// Without a Nomad deployment, a running allocation counts once its tasks have
// run for minRunning without a restart: one that fails right after it starts
// does not make the deployment healthy.
func TestStepHealthWaitsForTheTasksToRunLongEnough(t *testing.T) {
	for _, tc := range []struct {
		name string
		job  func() *api.Job
	}{
		{"service", func() *api.Job { return managed("web", "auto", nil) }},
		{"batch healthy once running", func() *api.Job {
			j := managed("web", "auto", map[string]string{meta.KeyHealthy: "running"})
			batch := api.JobTypeBatch
			j.Type = &batch
			return j
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			job := tc.job()
			d := h.applyingWithIndex("web", job, 9)
			h.liveApplied("web", job, 9, 3)
			alloc := nomadx.Alloc{ID: "a1", JobVersion: 3, ClientStatus: "running", DesiredStatus: "run"}

			// A task not running, for instance waiting to restart.
			h.nomad.setAllocs("web", alloc)
			h.step(d)
			if got := h.get(d.ID); got.State != store.StateApplying {
				t.Fatalf("with a task not running: state = %s, want applying", got.State)
			}

			alloc.Tasks = runningFrom(h.clock.Now())
			h.nomad.setAllocs("web", alloc)
			h.clock.Advance(minRunning - time.Second)
			h.step(h.get(d.ID))
			if got := h.get(d.ID); got.State != store.StateApplying {
				t.Fatalf("running for less than %s: state = %s, want applying", minRunning, got.State)
			}

			h.clock.Advance(2 * time.Second)
			h.step(h.get(d.ID))
			if got := h.get(d.ID); got.State != store.StateCompleted {
				t.Fatalf("running for %s: state = %s (%s), want completed", minRunning, got.State, got.Error)
			}
		})
	}
}

// A poststop task waits, pending, for the other tasks to stop: the allocation
// runs without it.
func TestStepHealthLeavesOutAPoststopTask(t *testing.T) {
	h := newHarness(t)
	main, cleanup, poststop := "main", "cleanup", "poststop"
	g := taskGroup("g", 1, false)
	g.Tasks = []*api.Task{{Name: main}, {Name: cleanup, Lifecycle: &api.TaskLifecycle{Hook: poststop}}}
	job := managed("web", "auto", nil, g)
	d := h.applyingWithIndex("web", job, 9)
	h.liveApplied("web", job, 9, 3)
	h.nomad.setAllocs("web", nomadx.Alloc{ID: "a1", JobVersion: 3, ClientStatus: "running", DesiredStatus: "run", TaskGroup: "g",
		Tasks: map[string]nomadx.Task{main: {State: "running", StartedAt: runningLongAgo}, cleanup: {State: "pending"}}})

	h.step(d)

	if got := h.get(d.ID); got.State != store.StateCompleted {
		t.Fatalf("state = %s (%s), want completed", got.State, got.Error)
	}
}

func TestRunningSince(t *testing.T) {
	at := func(sec int) time.Time { return runningLongAgo.Add(time.Duration(sec) * time.Second) }
	for name, tc := range map[string]struct {
		tasks   map[string]nomadx.Task
		leftOut map[string]bool
		want    time.Time
	}{
		"the latest start or restart": {tasks: map[string]nomadx.Task{
			"main": {State: "running", StartedAt: at(5)},
			"side": {State: "running", StartedAt: at(1), LastRestart: at(9)}}, want: at(9)},
		"a prestart task that finished well": {tasks: map[string]nomadx.Task{
			"init": {State: "dead", StartedAt: at(0)},
			"main": {State: "running", StartedAt: at(5)}}, want: at(5)},
		"a prestart task that failed": {tasks: map[string]nomadx.Task{
			"init": {State: "dead", Failed: true},
			"main": {State: "running", StartedAt: at(5)}}},
		"a task waiting to restart": {tasks: map[string]nomadx.Task{
			"main": {State: "pending", StartedAt: at(5), LastRestart: at(7)}}},
		"a poststop task": {tasks: map[string]nomadx.Task{
			"main":    {State: "running", StartedAt: at(5)},
			"cleanup": {State: "pending"}}, leftOut: map[string]bool{"cleanup": true}, want: at(5)},
		"a pending task that is not poststop": {tasks: map[string]nomadx.Task{
			"main":    {State: "running", StartedAt: at(5)},
			"cleanup": {State: "pending"}}, leftOut: map[string]bool{"other": true}},
		"no task yet": {},
	} {
		if got := runningSince(nomadx.Alloc{Tasks: tc.tasks}, tc.leftOut); !got.Equal(tc.want) {
			t.Errorf("%s: runningSince = %v, want %v", name, got, tc.want)
		}
	}
}

func TestStepHealthCompletedNotifiesWhenOptedIn(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", map[string]string{meta.KeyNotifyCompleted: "true"})
	d := h.applyingWithIndex("web", job, 9)
	h.liveApplied("web", job, 9, 3)
	h.nomad.setAllocs("web", nomadx.Alloc{ID: "a1", JobVersion: 3, ClientStatus: "running", Tasks: runningFrom(runningLongAgo)})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateCompleted {
		t.Fatalf("state = %s, want completed", got.State)
	}
	calls := h.notifier.waitFor(t, 1)
	if calls[0].ID != d.ID || calls[0].State != store.StateCompleted {
		t.Errorf("notify called with = %+v", calls[0])
	}
}

func TestStepHealthAllocationsPathFailedAlloc(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.applyingWithIndex("web", job, 9)
	h.liveApplied("web", job, 9, 3)
	h.nomad.setAllocs("web", nomadx.Alloc{ID: "a1", JobVersion: 3, ClientStatus: "failed", Failure: "oom"})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
}

// Without a Nomad deployment, a failed or lost allocation is what Nomad makes
// of it: one it replaced counts through its replacement, one it will
// reschedule is waited for, and one it gave up on fails the apply. A blocked
// evaluation may still place a lost allocation's replacement, never a failed
// one's.
func TestStepHealthAllocationsPathFollowsNomadsReschedule(t *testing.T) {
	failed := nomadx.Alloc{ID: "a1", JobVersion: 3, ClientStatus: "failed", DesiredStatus: "run", Failure: "exit code 1"}
	lost := nomadx.Alloc{ID: "a1", JobVersion: 3, ClientStatus: "lost", DesiredStatus: "stop", Failure: "alloc is lost since its node is down"}
	noRoom := nomadx.Evaluations{Blocked: true, NoRoom: "no room on 1 node (memory)"}
	for _, tc := range []struct {
		name    string
		allocs  []nomadx.Alloc
		evals   nomadx.Evaluations
		evalErr error
		want    store.State
		message string // of the transition, when it moves
	}{
		{
			name: "lost and replaced by a running one",
			allocs: []nomadx.Alloc{
				{ID: "a1", JobVersion: 3, ClientStatus: "lost", DesiredStatus: "stop", Failure: "alloc is lost since its node is down", NextAllocation: "a2"},
				{ID: "a2", JobVersion: 3, ClientStatus: "running", Tasks: runningFrom(runningLongAgo), DesiredStatus: "run"},
			},
			want: store.StateCompleted, message: "healthy after Nomad replaced 1 failed or lost allocation",
		},
		{
			name:   "failed, rescheduled after a delay",
			allocs: []nomadx.Alloc{withFollowup(failed, "e2")},
			want:   store.StateApplying,
		},
		{
			name:   "failed, Nomad has yet to evaluate it",
			allocs: []nomadx.Alloc{failed},
			evals:  nomadx.Evaluations{Pending: true},
			want:   store.StateApplying,
		},
		{
			name:    "failed, the evaluations can't be read",
			allocs:  []nomadx.Alloc{failed},
			evalErr: errors.New("nomad is unreachable"),
			want:    store.StateApplying,
		},
		{
			name:   "failed, Nomad gave up on it",
			allocs: []nomadx.Alloc{failed},
			want:   store.StateFailed, message: "apply did not become healthy: exit code 1",
		},
		{
			name:   "failed, Nomad gave up on it while another group waits for room",
			allocs: []nomadx.Alloc{failed},
			evals:  noRoom,
			want:   store.StateFailed, message: "apply did not become healthy: exit code 1",
		},
		{
			name:   "lost, its replacement waits for room",
			allocs: []nomadx.Alloc{lost},
			evals:  noRoom,
			want:   store.StateApplying,
		},
		{
			name:   "lost, Nomad gave up on it",
			allocs: []nomadx.Alloc{lost},
			want:   store.StateFailed, message: "apply did not become healthy: alloc is lost since its node is down",
		},
		{
			name: "the replacement failed too, and Nomad gave up",
			allocs: []nomadx.Alloc{
				withNext(failed, "a2"),
				{ID: "a2", JobVersion: 3, ClientStatus: "failed", DesiredStatus: "run", Failure: "exit code 2"},
			},
			want: store.StateFailed, message: "apply did not become healthy: exit code 2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			job := managed("web", "auto", nil)
			d := h.applyingWithIndex("web", job, 9)
			h.liveApplied("web", job, 9, 3)
			h.nomad.setAllocs("web", tc.allocs...)
			h.nomad.evals["web"] = tc.evals
			if tc.evalErr != nil {
				h.nomad.evalsErr["web"] = tc.evalErr
			}

			h.step(d)

			got := h.get(d.ID)
			if got.State != tc.want {
				t.Fatalf("state = %s (%s), want %s", got.State, got.Error, tc.want)
			}
			if tc.message == "" {
				return
			}
			evs, err := h.store.Events(context.Background(), d.ID)
			if err != nil {
				t.Fatal(err)
			}
			if last := evs[len(evs)-1]; last.To != tc.want || last.Message != tc.message {
				t.Errorf("last event = %s %q, want %s %q", last.To, last.Message, tc.want, tc.message)
			}
		})
	}
}

func withNext(a nomadx.Alloc, next string) nomadx.Alloc {
	a.NextAllocation = next
	return a
}

func withFollowup(a nomadx.Alloc, eval string) nomadx.Alloc {
	a.FollowupEvalID = eval
	return a
}

// The live job moved on after our register (an outside edit, e.g. while nops
// was down) and no Nomad deployment tracks our index: its allocations are not
// ours, so health must fail instead of reading them.
func TestStepHealthAllocationsPathLiveJobModifiedFails(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.applyingWithIndex("web", job, 9)
	h.liveApplied("web", job, 12, 4)
	h.nomad.setDrift("web", &api.JobDiff{Type: "Edited", ID: "web"})
	h.nomad.setAllocs("web", nomadx.Alloc{ID: "a1", JobVersion: 4, ClientStatus: "running", Tasks: runningFrom(runningLongAgo)})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateFailed {
		t.Fatalf("state = %s, want failed", got.State)
	}
	h.notifier.waitFor(t, 1)
}

// The job was purged from Nomad (outside nops, or a Nomad that lost its
// state) while its deployment waited for health: it fails at once, not at the
// apply timeout.
func TestStepHealthJobRemovedFromNomadFails(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.applyingWithIndex("web", job, 9)
	// No Nomad deployment and no live job: the fake answers ErrJobNotFound.

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateFailed || !strings.Contains(got.Error, "job removed from Nomad outside nops") {
		t.Fatalf("deployment = %s %q, want failed: job removed from Nomad outside nops", got.State, got.Error)
	}
	h.notifier.waitFor(t, 1)
}

func TestStepHealthCompletesToPostHookWhenDeclared(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", map[string]string{"nops_post_hook": "web-smoke"})
	d := h.applyingWithIndex("web", job, 9)
	h.nomad.setDeployment("web", &api.Deployment{ID: "dep-1", JobModifyIndex: 9, Status: api.DeploymentStatusSuccessful})

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StatePostHook {
		t.Fatalf("state = %s, want post_hook", got.State)
	}
}

// Without a Nomad deployment, a job Nomad placed only in part waits for the
// rest, and the apply timeout names what no node has room for.
func TestStepHealthAllocationsPathWaitsForRoom(t *testing.T) {
	for jobType, placed := range map[string]string{api.JobTypeService: "running", api.JobTypeBatch: "complete"} {
		t.Run(jobType, func(t *testing.T) {
			h := newHarness(t)
			h.engine.applyTimeout = time.Minute
			job := managed("web", "auto", nil)
			job.Type = &jobType
			d := h.applyingWithIndex("web", job, 9)
			h.liveApplied("web", job, 9, 3)
			h.nomad.setAllocs("web", nomadx.Alloc{ID: "a1", JobVersion: 3, ClientStatus: placed, Tasks: runningFrom(runningLongAgo), DesiredStatus: "run"})
			h.nomad.evals["web"] = nomadx.Evaluations{Blocked: true, NoRoom: "no room on 1 node (memory)"}

			h.step(d)
			if got := h.get(d.ID); got.State != store.StateApplying {
				t.Fatalf("state = %s (%s), want applying while part of the job is unplaced", got.State, got.Error)
			}

			h.clock.Advance(2 * time.Minute)
			h.step(d)
			got := h.get(d.ID)
			const want = "apply did not become healthy within 1m0s: no room on 1 node (memory)"
			if got.State != store.StateFailed || got.Error != want {
				t.Fatalf("state = %s %q, want failed %q", got.State, got.Error, want)
			}
		})
	}
}

// A system or sysbatch job runs on the nodes with room for it, as its Nomad
// deployment counts it: a node that stays full doesn't keep the deployment
// waiting, and the completion says which nodes had no room.
func TestStepHealthAllocationsPathPerNodeJobSkipsFullNodes(t *testing.T) {
	for jobType, placed := range map[string]string{api.JobTypeSystem: "running", api.JobTypeSysbatch: "complete"} {
		t.Run(jobType, func(t *testing.T) {
			h := newHarness(t)
			job := managed("web", "auto", nil)
			job.Type = &jobType
			d := h.applyingWithIndex("web", job, 9)
			h.liveApplied("web", job, 9, 3)
			h.nomad.setAllocs("web", nomadx.Alloc{ID: "a1", JobVersion: 3, ClientStatus: placed, Tasks: runningFrom(runningLongAgo), DesiredStatus: "run"})
			h.nomad.evals["web"] = nomadx.Evaluations{Blocked: true, NoRoom: "no room on 1 node (memory)"}

			h.step(d)

			got := h.get(d.ID)
			if got.State != store.StateCompleted {
				t.Fatalf("state = %s (%s), want completed", got.State, got.Error)
			}
			evs, err := h.store.Events(context.Background(), d.ID)
			if err != nil {
				t.Fatal(err)
			}
			const want = "healthy, but no room on 1 node (memory)"
			if last := evs[len(evs)-1]; last.Message != want {
				t.Errorf("last event message = %q, want %q", last.Message, want)
			}
		})
	}
}

// A system job's Nomad deployment succeeds without the nodes that have no
// room for it: the completion names them, as it does without a deployment.
func TestStepHealthSystemDeploymentNamesFullNodes(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	system := api.JobTypeSystem
	job.Type = &system
	d := h.applyingWithIndex("web", job, 9)
	h.nomad.setDeployment("web", &api.Deployment{ID: "dep-1", JobModifyIndex: 9, Status: api.DeploymentStatusSuccessful})
	h.nomad.evals["web"] = nomadx.Evaluations{Blocked: true, NoRoom: "no room on 1 node (memory)"}

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateCompleted {
		t.Fatalf("state = %s (%s), want completed", got.State, got.Error)
	}
	evs, err := h.store.Events(context.Background(), d.ID)
	if err != nil {
		t.Fatal(err)
	}
	const want = "healthy, but no room on 1 node (memory)"
	if last := evs[len(evs)-1]; last.Message != want {
		t.Errorf("last event message = %q, want %q", last.Message, want)
	}
}

func TestStepHealthTimeoutFails(t *testing.T) {
	h := newHarness(t)
	h.engine.applyTimeout = time.Minute
	job := managed("web", "auto", nil)
	d := h.applyingWithIndex("web", job, 9)
	// Still waiting: no Nomad deployment, no allocation yet.
	h.clock.Advance(2 * time.Minute)

	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateFailed {
		t.Fatalf("state = %s, want failed (timeout)", got.State)
	}
}

// The job's nops_apply_timeout bounds the wait for health in place of the
// configuration's, longer or shorter.
func TestStepHealthTimeoutOfTheJob(t *testing.T) {
	for _, tc := range []struct {
		name, timeout string
		before, after time.Duration
		want          string
	}{
		{"longer than the configuration's", "2h", 2 * time.Minute, 2*time.Hour + time.Second, "within 2h0m0s"},
		{"shorter than the configuration's", "30s", 29 * time.Second, 31 * time.Second, "within 30s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.engine.applyTimeout = time.Minute
			job := managed("web", "auto", map[string]string{meta.KeyApplyTimeout: tc.timeout}, taskGroup("g", 1, false))
			d := h.applyingWithIndex("web", job, 9)
			h.liveApplied("web", job, 9, 3) // registered, no allocation placed yet

			h.clock.Advance(tc.before)
			h.step(d)
			if got := h.get(d.ID); got.State != store.StateApplying {
				t.Fatalf("before the job's timeout: state = %s (%s), want applying", got.State, got.Error)
			}

			h.clock.Advance(tc.after - tc.before)
			h.step(h.get(d.ID))
			got := h.get(d.ID)
			if got.State != store.StateFailed || !strings.Contains(got.Error, tc.want) {
				t.Fatalf("after the job's timeout: state = %s (%q), want failed %s", got.State, got.Error, tc.want)
			}
		})
	}
}

// -- tests: Approve / Reject ---------------------------------------------

// pendingApproval is a pending_approval deployment of a job the last detection
// cycle read from git, as Approve requires.
func (h *harness) pendingApproval(jobID string, job *api.Job, specHash string) *store.Deployment {
	h.t.Helper()
	h.engine.replaceObservations(map[jobKey]Observation{{testNamespace, jobID}: {JobID: jobID, Namespace: testNamespace}})
	return h.pendingApprovalUnseen(jobID, job, specHash)
}

// pendingApprovalUnseen is one no detection cycle has read the job of.
func (h *harness) pendingApprovalUnseen(jobID string, job *api.Job, specHash string) *store.Deployment {
	h.t.Helper()
	specJSON := mustMarshal(h.t, job)
	d := &store.Deployment{
		JobID: jobID, Namespace: testNamespace, CommitSHA: "c1", SpecHash: specHash,
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyApproval, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		h.t.Fatal(err)
	}
	if err := h.store.Transition(context.Background(), d.ID, store.StatePendingApproval,
		store.Transition{From: store.StateDetected, Actor: "nops"}); err != nil {
		h.t.Fatal(err)
	}
	return h.get(d.ID)
}

func TestApproveRoutesLikeDetected(t *testing.T) {
	h := newHarness(t)
	d := h.pendingApproval("web", managed("web", "approval", nil), "h1")

	if err := h.engine.Approve(context.Background(), d.ID, "h1", "alice"); err != nil {
		t.Fatal(err)
	}

	got := h.get(d.ID)
	if got.State != store.StateApplying || got.DecidedBy != "alice" {
		t.Fatalf("deployment = %+v", got)
	}
}

func TestApproveWithPreHookGoesToPreHook(t *testing.T) {
	h := newHarness(t)
	d := h.pendingApproval("web", managed("web", "approval", map[string]string{"nops_pre_hook": "web-migrate"}), "h1")

	if err := h.engine.Approve(context.Background(), d.ID, "h1", "alice"); err != nil {
		t.Fatal(err)
	}

	got := h.get(d.ID)
	if got.State != store.StatePreHook {
		t.Fatalf("state = %s, want pre_hook", got.State)
	}
}

// A pending approval outlives its job's file while detection cannot tell a
// removed file from a broken one (docs/archive/engine-detection.md, "Not covered
// by a rule"): approving it then would register a job git no longer has.
func TestApproveRefusesAJobThatIsNotInGitAsOfTheLastCycle(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []gitwatch.File // the next commit
	}{
		{"removed while another file does not parse", []gitwatch.File{{Path: "other.nomad.hcl", Content: "typo"}}},
		{"its own file does not parse", []gitwatch.File{{Path: "web.nomad.hcl", Content: "typo"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.nomad.setFile("web-v1", managed("web", "approval", nil))
			h.nomad.setDrift("web", &api.JobDiff{Type: "Edited", ID: "web"})
			h.snap.set("c1", gitwatch.File{Path: "web.nomad.hcl", Content: "web-v1"})
			h.detect()
			d := h.active("web")

			h.nomad.setParseErr("typo", errors.New("invalid HCL"))
			h.snap.set("c2", tc.files...)
			h.detect()
			if got := h.get(d.ID); got.State != store.StatePendingApproval {
				t.Fatalf("setup: deployment = %s, want it still pending_approval (a broken file suspends the removal)", got.State)
			}

			err := h.engine.Approve(context.Background(), d.ID, d.SpecHash, "alice")
			if !errors.Is(err, ErrNotInRepo) {
				h.step(h.get(d.ID)) // what approving it does
				t.Fatalf("Approve = %v, want ErrNotInRepo; applying it registered %+v", err, h.nomad.registerCalls)
			}
			if got := h.get(d.ID); got.State != store.StatePendingApproval || got.DecidedBy != "" {
				t.Errorf("deployment = %s decided by %q, want it untouched", got.State, got.DecidedBy)
			}
			// Rejecting stays possible: a human can always close it.
			if err := h.engine.Reject(context.Background(), d.ID, "alice"); err != nil {
				t.Errorf("Reject = %v, want it to work", err)
			}
		})
	}
}

// Right after a start no cycle has read git yet: nothing is approvable until
// one has, and then it is.
func TestApproveWaitsForTheFirstDetectionCycle(t *testing.T) {
	h := newHarness(t)
	h.nomad.setFile("web-v1", managed("web", "approval", nil))
	h.nomad.setDrift("web", &api.JobDiff{Type: "Edited", ID: "web"})
	h.snap.set("c1", gitwatch.File{Path: "web.nomad.hcl", Content: "web-v1"})
	h.detect()
	d := h.active("web")

	h.restart(h.hooks)
	if err := h.engine.Approve(context.Background(), d.ID, d.SpecHash, "alice"); !errors.Is(err, ErrNotInRepo) {
		t.Fatalf("Approve before the first cycle = %v, want ErrNotInRepo", err)
	}
	h.detect()
	if err := h.engine.Approve(context.Background(), d.ID, d.SpecHash, "alice"); err != nil {
		t.Fatalf("Approve after the first cycle = %v", err)
	}
}

func TestApproveRefusesStaleSpecHash(t *testing.T) {
	h := newHarness(t)
	d := h.pendingApproval("web", managed("web", "approval", nil), "h1")

	err := h.engine.Approve(context.Background(), d.ID, "different-hash", "alice")
	if !errors.Is(err, ErrStaleApproval) {
		t.Fatalf("err = %v, want ErrStaleApproval", err)
	}
	if got := h.get(d.ID); got.State != store.StatePendingApproval {
		t.Errorf("a refused approval must not change state: %s", got.State)
	}
}

func TestApproveRefusesWrongState(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.createApplying("web", job, 0) // already applying, not pending_approval

	if err := h.engine.Approve(context.Background(), d.ID, "h1", "alice"); err == nil {
		t.Fatal("want an error approving a non-pending deployment")
	}
}

func TestApproveValidatesActorAndDeploymentID(t *testing.T) {
	h := newHarness(t)
	d := h.pendingApproval("web", managed("web", "approval", nil), "h1")

	if err := h.engine.Approve(context.Background(), d.ID, "h1", ""); err == nil {
		t.Error("want an error with no actor")
	}
	if err := h.engine.Approve(context.Background(), "missing-id", "h1", "alice"); err == nil {
		t.Error("want an error for an unknown deployment ID")
	}
}

func TestRejectRefusesWrongState(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.createApplying("web", job, 0) // already applying, not pending_approval

	if err := h.engine.Reject(context.Background(), d.ID, "alice"); err == nil {
		t.Fatal("want an error rejecting a non-pending deployment")
	}
	if err := h.engine.Reject(context.Background(), d.ID, ""); err == nil {
		t.Error("want an error with no actor")
	}
}

func TestRejectMovesToRejected(t *testing.T) {
	h := newHarness(t)
	d := h.pendingApproval("web", managed("web", "approval", nil), "h1")

	if err := h.engine.Reject(context.Background(), d.ID, "alice"); err != nil {
		t.Fatal(err)
	}

	got := h.get(d.ID)
	if got.State != store.StateRejected || got.DecidedBy != "alice" {
		t.Fatalf("deployment = %+v", got)
	}
}

// -- tests: the apply cycle's in-flight guard and the detection race -----

func TestApplyCycleNeverStartsTheSameDeploymentTwice(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	d := h.createApplying("web", job, 0)

	if !h.engine.startApply(d.ID) {
		t.Fatal("first startApply should succeed")
	}
	if h.engine.startApply(d.ID) {
		t.Fatal("a second startApply for the same ID must fail while the first is in flight")
	}
	h.engine.finishApply(d.ID)
	if !h.engine.startApply(d.ID) {
		t.Fatal("startApply should succeed again once the deployment is no longer in flight")
	}
}

func runApplyInBackground(t *testing.T, e *Engine) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		e.RunApply(ctx)
		close(done)
	}()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("RunApply did not stop after ctx was cancelled")
		}
	}
}

// TestRunApplyInitialAndTicker checks that RunApply advances a deployment
// right away and again on every EngineInterval tick.
func TestRunApplyInitialAndTicker(t *testing.T) {
	h := newHarness(t)
	h.engine.engineInterval = 20 * time.Millisecond
	job := managed("web", "auto", map[string]string{"nops_pre_hook": "web-migrate"})
	specJSON := mustMarshal(t, job)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyAuto, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}

	stop := runApplyInBackground(t, h.engine)
	defer stop()

	waitUntil(t, func() bool { return h.get(d.ID).State == store.StatePreHook },
		"RunApply did not advance detected -> pre_hook on the initial cycle")

	h.hooks.setResult(d.ID, "pre", hooks.Result{State: store.HookSucceeded})
	waitUntil(t, func() bool { return h.get(d.ID).State == store.StateApplying },
		"RunApply did not advance pre_hook -> applying on the ticker")
}

func TestApplyTransitionLogsStoreErrorWithoutPanicking(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	specJSON := mustMarshal(t, job)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyAuto, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}

	h.step(d) // the store is closed: applyTransition must log and return, not panic
}

func TestApplyStepDropsSilentlyOnDetectionRace(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", nil)
	specJSON := mustMarshal(t, job)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyAuto, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	// Detection superseded it concurrently.
	if err := h.store.Transition(context.Background(), d.ID, store.StateSuperseded,
		store.Transition{From: store.StateDetected, Actor: "nops"}); err != nil {
		t.Fatal(err)
	}

	// applyStep still holds the stale, in-memory "detected" copy: it must not
	// panic or corrupt the row, just drop it (logged, not asserted here).
	h.step(d)

	got := h.get(d.ID)
	if got.State != store.StateSuperseded {
		t.Fatalf("state = %s, want superseded (untouched)", got.State)
	}
}

// nops registers the spec git holds and nothing else: no meta of its own in
// the live job (invariant 5), and no Nomad PreserveCounts, which keeps the
// count of every group (docs/philosophy.md, patterns reused from nomad-gitops).
func TestStepRegisterRegistersTheSpecUnchanged(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "auto", map[string]string{"owner": "team-a"})
	h.nomad.setDrift("web", &api.JobDiff{Type: "Edited", ID: "web"})
	d := h.createApplying("web", job, 0)

	h.step(d)

	if len(h.nomad.registerCalls) != 1 {
		t.Fatalf("register calls = %+v, want 1", h.nomad.registerCalls)
	}
	if h.nomad.registerCalls[0].preserve {
		t.Error("register asked Nomad to preserve the counts of every group")
	}
	live, ok := h.nomad.live["web"]
	if !ok {
		t.Fatal("nothing was registered")
	}
	if !reflect.DeepEqual(live.Meta, job.Meta) {
		t.Errorf("registered meta = %v, want exactly git's %v", live.Meta, job.Meta)
	}
}

// Invariant 3: a deployment under approval is only ever moved on by a human
// (Engine.Approve). A `detected` one is transient there (detection moves it to
// pending_approval right after creating it), but apply picks up every
// `detected` deployment, so it must not touch one whose policy is approval.
func TestStepDetectedNeverAdvancesADeploymentUnderApproval(t *testing.T) {
	h := newHarness(t)
	job := managed("web", "approval", nil)
	specJSON := mustMarshal(t, job)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyApproval, CASIndex: 0,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}

	h.step(d)

	if got := h.get(d.ID); got.State != store.StateDetected {
		t.Fatalf("state = %s, want detected: apply moved a deployment that needs a human", got.State)
	}
	if len(h.nomad.registerCalls) != 0 {
		t.Errorf("nothing may be registered: %+v", h.nomad.registerCalls)
	}
}

// docs/logs-and-notifications.md: every failed deployment is logged at ERROR with the
// deployment, the job, the phase it failed in and the cause; the other
// transitions stay at INFO.
func TestAFailedDeploymentIsLoggedAtError(t *testing.T) {
	var buf bytes.Buffer
	h := newHarness(t)
	h.engine.log = slog.New(slog.NewTextHandler(&buf, nil)).With("job", "web", "namespace", testNamespace)

	// Failed while applying the pre-hook.
	job := managed("web", "auto", map[string]string{"nops_pre_hook": "web-migrate"})
	specJSON := mustMarshal(t, job)
	d := &store.Deployment{
		JobID: "web", Namespace: testNamespace, CommitSHA: "c1", SpecHash: "h1",
		JobSpec: specJSON, Hooks: frozenFromSpec(specJSON), Policy: store.PolicyAuto,
	}
	if err := h.store.CreateDeployment(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Transition(context.Background(), d.ID, store.StatePreHook,
		store.Transition{From: store.StateDetected, Actor: "nops"}); err != nil {
		t.Fatal(err)
	}
	d = h.get(d.ID)
	h.hooks.setResult(d.ID, "pre", hooks.Result{State: store.HookFailed, Error: "exit code 1"})
	h.step(d)

	out := buf.String()
	for _, want := range []string{"level=ERROR", "deployment failed", "deployment_id=" + d.ID, "phase=pre", "exit code 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("the failure of the pre-hook is not logged with %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "level=INFO msg=\"deployment failed\"") {
		t.Errorf("a failed deployment is logged at INFO:\n%s", out)
	}

	// Failed at detection: a declared hook is not in the repository.
	buf.Reset()
	h.nomad.setFile("api-v1", managed("api", "auto", map[string]string{"nops_pre_hook": "api-migrate"}))
	h.nomad.setDrift("api", &api.JobDiff{Type: "Edited", ID: "api"})
	h.snap.set("c1", gitwatch.File{Path: "api.nomad.hcl", Content: "api-v1"})
	h.detect()
	out = buf.String()
	for _, want := range []string{"level=ERROR", "deployment failed", "phase=detection", "not found in repo"} {
		if !strings.Contains(out, want) {
			t.Errorf("the failure at detection is not logged with %q:\n%s", want, out)
		}
	}

	// A move that is not a failure is not an error.
	buf.Reset()
	h.nomad.setFile("db-v1", managed("db", "approval", nil))
	h.nomad.setDrift("db", &api.JobDiff{Type: "Edited", ID: "db"})
	h.snap.set("c2", gitwatch.File{Path: "db.nomad.hcl", Content: "db-v1"})
	h.detect()
	if out := buf.String(); strings.Contains(out, "level=ERROR") || !strings.Contains(out, "deployment pending_approval") {
		t.Errorf("pending_approval must be logged, at INFO:\n%s", out)
	}
}

// A target that never has an allocation of its own has nothing to wait for
// once registered: a periodic or parameterized job only spawns children (or
// waits to be dispatched), and a job whose groups all have count 0 places
// nothing. Waiting for an allocation would fail it after apply_timeout.
func TestStepHealthOfATargetThatNeverHasAnAllocationCompletes(t *testing.T) {
	periodic := managed("web", "auto", nil, taskGroup("g", 1, false))
	periodic.Periodic = &api.PeriodicConfig{SpecType: strPtr("cron"), Spec: strPtr("0 0 1 1 *")}
	parameterized := managed("web", "auto", nil, taskGroup("g", 1, false))
	parameterized.ParameterizedJob = &api.ParameterizedJobConfig{}
	zero := managed("web", "auto", nil, taskGroup("g", 0, false), taskGroup("h", 0, false))

	for name, job := range map[string]*api.Job{"periodic": periodic, "parameterized": parameterized, "zero count": zero} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			d := h.applyingWithIndex("web", job, 9)
			h.liveApplied("web", job, 9, 3) // no allocation, and there never will be

			h.step(d)

			if got := h.get(d.ID); got.State != store.StateCompleted {
				t.Fatalf("state = %s (%s), want completed", got.State, got.Error)
			}
		})
	}
}

// The other side: a job that does place allocations still waits for them, and
// a group with count 0 next to one with a count does not make it healthy.
func TestStepHealthStillWaitsForAJobThatPlacesAllocations(t *testing.T) {
	job := managed("web", "auto", nil, taskGroup("g", 0, false), taskGroup("h", 2, false))
	h := newHarness(t)
	d := h.applyingWithIndex("web", job, 9)
	h.liveApplied("web", job, 9, 3) // scheduling has not produced an allocation yet

	h.step(d)

	if got := h.get(d.ID); got.State != store.StateApplying {
		t.Fatalf("state = %s, want applying (still waiting)", got.State)
	}
}

func strPtr(s string) *string { return &s }
