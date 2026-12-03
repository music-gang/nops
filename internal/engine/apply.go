package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/hashicorp/nomad/api"

	"github.com/music-gang/nops/internal/hooks"
	"github.com/music-gang/nops/internal/meta"
	"github.com/music-gang/nops/internal/nomadx"
	"github.com/music-gang/nops/internal/store"
)

// ErrStaleApproval is returned by Approve when the caller's specHash no
// longer matches the deployment's current one: invariant 3, an approval is
// valid for (deployment_id, spec_hash) and never transfers to another spec.
var ErrStaleApproval = errors.New("approval no longer matches the deployment's current spec")

// ErrNotInRepo is returned by Approve when the deployment's job is not among the
// managed jobs of the last detection cycle: it was removed from git, or its file
// does not parse (or has not been read yet, right after a start). Approving it
// would register a spec git no longer asks for.
var ErrNotInRepo = errors.New("the job is not in the repository as of the last detection cycle")

// ErrNomadError is returned by Approve when the last detection cycle could not
// read or plan the deployment's job in Nomad: nothing confirms that the diff
// approved is still the one to apply. The error that follows says what failed.
var ErrNomadError = errors.New("Nomad couldn't read or plan the job in the last detection cycle")

// RunApply runs the apply loop: every EngineInterval it picks up every
// non-terminal deployment and advances it by one step, one goroutine per
// deployment, until ctx is done. See docs/archive/engine-apply.md.
func (e *Engine) RunApply(ctx context.Context) {
	e.applyCycle(ctx)
	ticker := time.NewTicker(e.engineInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.applyCycle(ctx)
		}
	}
}

// applyCycle starts one goroutine per active deployment not already being
// worked on. A deployment already in flight from a previous, still-running
// cycle is left alone: the in-process set (not a new store column) is enough
// to keep two overlapping ticks from starting the same deployment twice,
// since the DB's own per-job lock (invariant 6) is about which job has an
// active deployment, not which deployment is currently being stepped.
func (e *Engine) applyCycle(ctx context.Context) {
	active, err := e.store.ListActive(ctx)
	if err != nil {
		e.log.ErrorContext(ctx, "apply cycle: list active deployments", "error", err)
		return
	}
	e.mu.Lock()
	e.applyAt = e.now()
	e.mu.Unlock()
	e.forgetNoRoom(active)
	for _, d := range active {
		if !e.managedNS[d.Namespace] || !e.startApply(d.ID) {
			continue
		}
		go func(d *store.Deployment) {
			defer e.finishApply(d.ID)
			e.applyStep(ctx, d)
		}(d)
	}
}

func (e *Engine) startApply(id string) bool {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	if _, ok := e.inFlight[id]; ok {
		return false
	}
	e.inFlight[id] = struct{}{}
	return true
}

func (e *Engine) finishApply(id string) {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	delete(e.inFlight, id)
}

// newNoRoom records cause as what deployment id waits for, and reports
// whether it differs from the one recorded before.
func (e *Engine) newNoRoom(id, cause string) bool {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	if e.noRoom[id] == cause {
		return false
	}
	if cause == "" {
		delete(e.noRoom, id)
	} else {
		e.noRoom[id] = cause
	}
	return true
}

// forgetNoRoom drops the causes recorded for deployments no longer active.
func (e *Engine) forgetNoRoom(active []*store.Deployment) {
	ids := make(map[string]bool, len(active))
	for _, d := range active {
		ids[d.ID] = true
	}
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	for id := range e.noRoom {
		if !ids[id] {
			delete(e.noRoom, id)
		}
	}
}

// applyStep advances one deployment by exactly one step, driven by its
// current state. A Nomad or SQLite error is logged and leaves the deployment
// where it is for the next cycle to retry (fail loud, retry); only a hook
// Result or a CAS conflict actually closes it. pending_approval is never
// reached here: the only way out of it is Approve or Reject.
func (e *Engine) applyStep(ctx context.Context, d *store.Deployment) {
	log := e.jobLog(d).With("deployment_id", d.ID)
	switch d.State {
	case store.StateDetected:
		e.stepDetected(ctx, log, d)
	case store.StatePreHook:
		e.stepHook(ctx, log, d, "pre")
	case store.StateApplying:
		e.stepApplying(ctx, log, d)
	case store.StatePostHook:
		e.stepHook(ctx, log, d, "post")
	}
}

// jobLog is the logger of a deployment's job. It has no deployment_id:
// transition adds it to its own lines, so a logger that already carried it would
// put the key twice in the line.
func (e *Engine) jobLog(d *store.Deployment) *slog.Logger {
	return e.log.With("job", d.JobID, "namespace", d.Namespace)
}

// applyTransition wraps transition for apply's own steps: a store failure or
// an illegal/conflicting move is logged here (with log, the step's, which has
// the deployment_id) and does not stop the caller. A deployment that ends here
// (completed or failed) asks for a detection cycle: what the dashboard says
// about the job (in sync, blocked) comes from the last cycle, which is from
// before the apply.
func (e *Engine) applyTransition(ctx context.Context, log *slog.Logger, d *store.Deployment, to store.State, message string) {
	if err := e.transition(ctx, e.jobLog(d), d, to, message); err != nil {
		log.ErrorContext(ctx, "transition", "to", to, "error", err)
		return
	}
	if to == store.StateCompleted || to == store.StateFailed {
		e.kickDetection()
	}
}

// parseJobSpec decodes the exact job nops will register, as stored at
// detection time (docs/archive/engine-detection.md#job_spec-keeps-the-full-unredacted-spec).
//
// The job goes where its deployment says: the deployment's namespace is the
// one its CAS index was read in, and Plan and RegisterCAS act on the job's own.
func parseJobSpec(d *store.Deployment) (*api.Job, error) {
	var job api.Job
	if err := json.Unmarshal([]byte(d.JobSpec), &job); err != nil {
		return nil, fmt.Errorf("decode job spec of %s: %w", d.ID, err)
	}
	job.Namespace = &d.Namespace
	return &job, nil
}

// nextAfterDecision picks pre_hook or applying for a deployment about to
// start applying: pre_hook if the target spec declares any nops_pre_hook, else
// applying straight away. A rerun has no register to prepare for: it goes
// straight to applying. Used both for an auto deployment leaving detected and
// for Approve leaving pending_approval.
func nextAfterDecision(d *store.Deployment, job *api.Job) store.State {
	if Rerun(d) {
		return store.StateApplying
	}
	if len(meta.ParseJob(job).PreHooks) > 0 {
		return store.StatePreHook
	}
	return store.StateApplying
}

func (e *Engine) stepDetected(ctx context.Context, log *slog.Logger, d *store.Deployment) {
	if d.Policy != store.PolicyAuto {
		// Invariant 3: only Approve moves a deployment under approval on.
		// Detection creates one pending_approval, so this is a deployment an
		// older nops left `detected` (it moved it in a second write): detection
		// puts it right (see reconcileDeployment), and is asked to do it now.
		log.DebugContext(ctx, "detected deployment under approval left to detection")
		e.kickDetection()
		return
	}
	job, err := parseJobSpec(d)
	if err != nil {
		log.ErrorContext(ctx, "decode job spec", "error", err)
		return
	}
	// A hold gates the start: a deployment that was `detected` before the job was
	// paused, or before its sync window closed, is not advanced. Detection puts
	// it aside (see reconcileDeployment), and is asked to do it now. The window
	// is the one the deployment froze, with its spec, unless a person lifted it for
	// this deployment (Deploy now). A store error is not "not
	// held": the deployment waits for the next cycle rather than start on a
	// guess (invariant 7).
	pause, err := e.pauseOf(ctx, d.Namespace, d.JobID)
	if err != nil {
		log.ErrorContext(ctx, "read the job's pause", "error", err)
		return
	}
	if hold := holdOn(holdFrom(pause, e.windowStatus(meta.ParseJob(job))), d); hold != nil {
		log.DebugContext(ctx, "detected deployment of a held job left to detection", "reason", hold.Reason)
		e.kickDetection()
		return
	}
	e.applyTransition(ctx, log, d, nextAfterDecision(d, job), "")
}

// stepHook runs the deployment's hooks for phase ("pre" or "post"), one after
// the other in the order they are declared, and moves it on once all of them
// have succeeded; the first one to fail or time out stops the phase and fails
// the deployment. The hooks are the ones the deployment froze at detection:
// each one's revision is registered here, right before it is dispatched, from
// that spec (nothing of a hook is in Nomad before the deployment is approved,
// and what runs is what was approved). An error from registering a revision
// or from Hooks.Run (Nomad or SQLite) is left for the next cycle to retry, and
// a registration that keeps failing for the hook's timeout fails the
// deployment, as an unreachable hook would.
//
// A hook whose run already finished returns its stored result without being
// dispatched again, so a step that starts over, after an error or a restart,
// carries on at the first hook that has not finished.
func (e *Engine) stepHook(ctx context.Context, log *slog.Logger, d *store.Deployment, phase string) {
	job, err := parseJobSpec(d)
	if err != nil {
		log.ErrorContext(ctx, "decode job spec", "error", err)
		return
	}
	frozen, err := e.store.DeploymentHooks(ctx, d.ID)
	if err != nil {
		log.ErrorContext(ctx, "read frozen hooks", "phase", phase, "error", err)
		return
	}
	var phaseHooks []store.DeploymentHook
	for _, h := range frozen {
		if h.Phase == phase {
			phaseHooks = append(phaseHooks, h)
		}
	}
	if len(phaseHooks) == 0 {
		// Detection freezes every hook a deployment declares and only routes
		// here for one that does: no row means a deployment made before hooks
		// were frozen. Nothing to run and nothing to wait for: fail it, and
		// the job's next deployment starts from a clean state.
		e.applyTransition(ctx, log, d, store.StateFailed,
			fmt.Sprintf("%s-hook: the deployment has no frozen hook (created by an older nops): push a new commit or retry it", phase))
		return
	}

	for i, hook := range phaseHooks {
		timeout := frozenTimeout(hook)
		if err := e.registerRevision(ctx, log, d.Namespace, hook); err != nil {
			log.ErrorContext(ctx, "register hook revision", "phase", phase, "hook", hook.HookID, "revision", hook.Revision, "error", err)
			if e.now().Sub(e.hookStart(ctx, log, d, phase, phaseHooks, i)) >= timeout {
				e.applyTransition(ctx, log, d, store.StateFailed, hookFailure(phase,
					fmt.Sprintf("%s: could not register it within %s: %v", hook.HookID, timeout, err)))
			}
			return
		}

		res, err := e.hooks.Run(ctx, hooks.Request{
			DeploymentID: d.ID, Namespace: d.Namespace, Phase: phase, Position: hook.Position, HookJobID: hook.Revision,
			Commit: d.CommitSHA, Timeout: timeout, Target: job,
		})
		if err != nil {
			log.ErrorContext(ctx, "run hook", "phase", phase, "hook", hook.HookID, "error", err)
			return
		}
		switch res.State {
		case store.HookSucceeded:
			continue
		case store.HookFailed, store.HookTimedOut:
			e.applyTransition(ctx, log, d, store.StateFailed, hookFailure(phase,
				fmt.Sprintf("%s %s: %s", hook.HookID, res.State, res.Error)))
			return
		}
		// running/dispatching: Run only returns once terminal or on error, so
		// this case does not occur; stop here and look again next cycle.
		return
	}

	next := store.StateApplying
	if phase == "post" {
		next = store.StateCompleted
	}
	e.applyTransition(ctx, log, d, next, "")
}

// hookStart is when the hook at index i of the phase became the one being
// worked on: when the previous one finished, or when the deployment entered
// the phase for the first.
func (e *Engine) hookStart(ctx context.Context, log *slog.Logger, d *store.Deployment, phase string, phaseHooks []store.DeploymentHook, i int) time.Time {
	if i == 0 {
		return d.UpdatedAt
	}
	prev, err := e.store.GetHookRun(ctx, d.ID, phase, phaseHooks[i-1].Position)
	if err != nil || prev.FinishedAt.IsZero() {
		if err != nil {
			log.ErrorContext(ctx, "read the previous hook run", "phase", phase, "error", err)
		}
		return d.UpdatedAt
	}
	return prev.FinishedAt
}

// hookFailure words why a deployment failed in a hook phase, and what that
// leaves behind: a pre-hook has not touched the job, a post-hook runs after it
// is live.
func hookFailure(phase, what string) string {
	reason := fmt.Sprintf("%s-hook %s", phase, what)
	if phase == "pre" {
		return reason + " (live job left untouched)"
	}
	return reason + " (apply already live, not undone)"
}

func (e *Engine) stepApplying(ctx context.Context, log *slog.Logger, d *store.Deployment) {
	if d.AppliedIndex == 0 {
		e.stepRegister(ctx, log, d)
		return
	}
	e.stepHealth(ctx, log, d)
}

// stepRegister performs (or recovers) the CAS register of a deployment
// entering applying, following invariant 1 (a fresh plan right before) and
// invariant 2 (CAS on the saved cas_index). A Nomad error before the register
// has gone through is retried next cycle, bounded by ApplyTimeout like the wait
// for health (see registerRetry).
//
// The count of a group with a scaling block is taken from the live job, as
// detection planned it. For a deployment that knows the diff it was detected
// with (DiffHash), a live index that moved while a fresh plan still shows that
// diff is a scale: the step saves the new index and ends, and the next one
// plans again and registers at it. A CAS conflict is checked the same way at
// the next step, within ApplyTimeout.
func (e *Engine) stepRegister(ctx context.Context, log *slog.Logger, d *store.Deployment) {
	job, err := parseJobSpec(d)
	if err != nil {
		log.ErrorContext(ctx, "decode job spec", "error", err)
		return
	}

	live, err := e.nomad.Job(ctx, d.Namespace, d.JobID)
	var liveIndex uint64
	switch {
	case errors.Is(err, nomadx.ErrJobNotFound):
	case err != nil:
		log.ErrorContext(ctx, "get live job", "error", err)
		e.registerRetry(ctx, log, d, err)
		return
	default:
		liveIndex = derefUint64(live.JobModifyIndex)
		if job, err = substituteScalingCounts(job, live); err != nil {
			log.ErrorContext(ctx, "copy live scaling counts", "error", err)
			return
		}
		nextVersion(job, live)
	}

	var evalID string
	registered := false
	if liveIndex == d.CASIndex {
		plan, err := e.nomad.Plan(ctx, job)
		if err != nil {
			log.ErrorContext(ctx, "plan job", "error", err)
			e.registerRetry(ctx, log, d, err)
			return
		}
		switch {
		case plan.Diff != nil && plan.Diff.Type != "None":
			res, err := e.nomad.RegisterCAS(ctx, job, d.CASIndex, false, submissionOf(d))
			if err != nil {
				if errors.Is(err, nomadx.ErrCASConflict) {
					if d.DiffHash != "" {
						// The live job moved after the read: the next step plans
						// again and tells a scale from an edit.
						log.InfoContext(ctx, "live job moved before the register: checked again next cycle", "error", err)
						e.registerRetry(ctx, log, d, err)
						return
					}
					e.applyTransition(ctx, log, d, store.StateFailed, "job modified outside nops: "+err.Error())
					return
				}
				log.ErrorContext(ctx, "register", "error", err)
				e.registerRetry(ctx, log, d, err)
				return
			}
			evalID, registered = res.EvalID, true
			if res.Warnings != "" {
				log.WarnContext(ctx, "nomad warnings on the register", "warnings", res.Warnings)
			}
		case Rerun(d):
			// Nothing to register, and nothing is: the plan is empty (invariant
			// 1). The live job is the one this retry waits on, as when a register
			// went through before a crash.
		default:
			e.applyTransition(ctx, log, d, store.StateCompleted, "already in sync")
			return
		}
	} else {
		// The live index moved since detection: either the register already
		// happened (a crash between it succeeding and the next step) or a
		// real conflict. A plan of our spec against the live job tells them
		// apart (docs/deployment-lifecycle.md#recovery-after-a-crash).
		plan, err := e.nomad.Plan(ctx, job)
		if err != nil {
			log.ErrorContext(ctx, "plan job", "error", err)
			e.registerRetry(ctx, log, d, err)
			return
		}
		if plan.Diff != nil && plan.Diff.Type != "None" {
			fresh, err := diffHashOf(plan.Diff)
			if err != nil {
				log.ErrorContext(ctx, "hash plan diff", "error", err)
				return
			}
			if sameDiff(d.DiffHash, fresh) {
				// A scale since detection: the register waits for the next step,
				// at the new index and after a fresh plan (invariants 1, 2 and 7).
				if err := e.moveCASIndex(ctx, e.jobLog(d), d, liveIndex); err != nil {
					log.ErrorContext(ctx, "move cas index", "error", err)
				}
				return
			}
			e.applyTransition(ctx, log, d, store.StateFailed, "conflict: live job changed and our spec no longer applies")
			return
		}
		// Already applied: evalID stays empty, nothing more to register.
	}

	applied, err := e.nomad.Job(ctx, d.Namespace, d.JobID)
	if err != nil {
		log.ErrorContext(ctx, "re-read live job after register", "error", err)
		return
	}
	appliedIndex := derefUint64(applied.JobModifyIndex)
	if err := e.store.SetApplied(ctx, d.ID, appliedIndex, derefUint64(applied.Version), evalID); err != nil {
		log.ErrorContext(ctx, "record applied index", "error", err)
		return
	}
	msg := "apply registered"
	if !registered {
		msg = "nothing to register: waiting for the live job to be healthy"
	}
	log.InfoContext(ctx, msg, "applied_index", appliedIndex)
}

// nextVersion gives job the version after the live one. Nomad reads a register
// without a source at a version that isn't above the live one as a revert, and
// attaches the source of that version: a parsed job is at version 0. The version
// is read with the CAS index and Nomad changes it only with the index, so a
// register that passes the check has the right one.
func nextVersion(job, live *api.Job) {
	next := uint64(0)
	if live.Version != nil {
		next = *live.Version
	}
	next++
	job.Version = &next
}

// submissionOf is the source Nomad keeps with the version d registers: the file
// and var-file its spec was parsed from. A deployment created before they were
// recorded has none, and registers without a source.
func submissionOf(d *store.Deployment) *api.JobSubmission {
	if d.JobSource == "" {
		return nil
	}
	return &api.JobSubmission{Source: d.JobSource, Format: "hcl2", Variables: d.JobVars}
}

// registerRetry follows a Nomad error that stopped the register step before it
// went through: the deployment stays applying for the next cycle to try again,
// unless it has been applying for ApplyTimeout already. Some errors never heal
// by themselves (a namespace that is gone from Nomad, a token without
// submit-job, a spec Nomad refuses), and a deployment left applying would hold
// the job's only active slot (invariant 6) for good. The clock is the same as
// stepHealth's: the "-> applying" event, which a restart does not move.
func (e *Engine) registerRetry(ctx context.Context, log *slog.Logger, d *store.Deployment, cause error) {
	timeout, err := e.ApplyTimeout(d)
	if err != nil {
		log.ErrorContext(ctx, "read the apply timeout", "error", err)
		return
	}
	since, err := e.store.AppliedSince(ctx, d.ID)
	if err != nil {
		log.ErrorContext(ctx, "read applied timestamp", "error", err)
		return
	}
	if e.now().After(since.Add(timeout)) {
		e.applyTransition(ctx, log, d, store.StateFailed,
			fmt.Sprintf("could not register within %s: %v", timeout, cause))
	}
}

// ApplyTimeout is how long an apply of d may take: the job's
// nops_apply_timeout in the spec d froze at detection, so an approval covers
// it, or else the apply_timeout of the configuration.
func (e *Engine) ApplyTimeout(d *store.Deployment) (time.Duration, error) {
	job, err := parseJobSpec(d)
	if err != nil {
		return 0, err
	}
	return e.applyTimeoutOf(job), nil
}

// applyTimeoutOf is ApplyTimeout for the job spec of a deployment.
func (e *Engine) applyTimeoutOf(job *api.Job) time.Duration {
	if t := meta.ParseJob(job).ApplyTimeout; t > 0 {
		return t
	}
	return e.applyTimeout
}

// stepHealth waits for the applied job version to become healthy, bounded by
// ApplyTimeout counted from the "-> applying" event, or from the promotion of
// the canaries if the Nomad deployment waited for one. While it waits for a
// person to promote them there is no bound: that is not a failure to become
// healthy (see docs/archive/engine-apply.md, decision 10).
func (e *Engine) stepHealth(ctx context.Context, log *slog.Logger, d *store.Deployment) {
	waiting := !d.PromotionWaitSince.IsZero() && d.PromotedAt.IsZero()
	timeout, err := e.ApplyTimeout(d)
	if err != nil {
		log.ErrorContext(ctx, "read the apply timeout", "error", err)
		return
	}
	if !waiting {
		since, err := e.store.AppliedSince(ctx, d.ID)
		if err != nil {
			log.ErrorContext(ctx, "read applied timestamp", "error", err)
			return
		}
		if !d.PromotedAt.IsZero() {
			since = d.PromotedAt
		}
		if e.now().After(since.Add(timeout)) {
			msg := fmt.Sprintf("apply did not become healthy within %s", timeout)
			evals, err := e.nomad.Evaluations(ctx, d.Namespace, d.JobID)
			switch {
			case err != nil:
				log.ErrorContext(ctx, "read why part of the job is unplaced", "error", err)
			case evals.NoRoom != "":
				msg += ": " + evals.NoRoom
			}
			e.applyTransition(ctx, log, d, store.StateFailed, msg)
			return
		}
	}

	verdict, reason, err := e.applyHealth(ctx, log, d)
	if errors.Is(err, nomadx.ErrJobNotFound) {
		// Nops reads without stale queries, so a job it just registered is never
		// reported missing: it was removed after the register.
		e.applyTransition(ctx, log, d, store.StateFailed, "job removed from Nomad outside nops while waiting for health")
		return
	}
	if err != nil {
		log.ErrorContext(ctx, "check apply health", "error", err)
		return // retried next cycle, still bounded by the timeout above unless waiting for a promotion
	}
	switch verdict {
	case healthFailed:
		e.applyTransition(ctx, log, d, store.StateFailed, "apply did not become healthy: "+reason)
	case healthHealthy:
		job, err := parseJobSpec(d)
		if err != nil {
			log.ErrorContext(ctx, "decode job spec", "error", err)
			return
		}
		next := store.StateCompleted
		if len(meta.ParseJob(job).PostHooks) > 0 {
			next = store.StatePostHook
		}
		e.applyTransition(ctx, log, d, next, reason)
	case healthAwaitingPromotion:
		e.awaitPromotion(ctx, log, d)
	case healthPromoted:
		if waiting {
			e.promoted(ctx, log, d, timeout)
		}
	default:
		// still waiting: nothing to do this cycle but say once why, when no
		// node has room for part of the job.
		if e.newNoRoom(d.ID, reason) && reason != "" {
			log.WarnContext(ctx, "apply waits: no node has room for part of the job", "cause", reason)
		}
	}
}

// awaitPromotion records, once, that the deployment waits for a person to
// promote its canaries in Nomad, and tells them. The notification follows the
// write (invariant 7) and is sent only by the call that wrote it, so a restart
// or another cycle does not send it again.
func (e *Engine) awaitPromotion(ctx context.Context, log *slog.Logger, d *store.Deployment) {
	wrote, err := e.store.MarkAwaitingPromotion(ctx, d.ID)
	if err != nil {
		log.ErrorContext(ctx, "record the wait for a canary promotion", "error", err)
		return
	}
	if !wrote {
		return
	}
	log.InfoContext(ctx, "deployment waiting for canary promotion in Nomad")
	fresh, err := e.store.GetDeployment(ctx, d.ID)
	if err != nil {
		log.ErrorContext(ctx, "reload deployment before notify", "error", err)
		return
	}
	go e.notifier.Notify(ctx, fresh, "")
}

// promoted records that the canaries a deployment waited for are promoted: the
// apply timeout counts again, from now, for the rest of the rollout.
func (e *Engine) promoted(ctx context.Context, log *slog.Logger, d *store.Deployment, timeout time.Duration) {
	wrote, err := e.store.MarkPromoted(ctx, d.ID)
	if err != nil {
		log.ErrorContext(ctx, "record the promotion of the canaries", "error", err)
		return
	}
	if wrote {
		log.InfoContext(ctx, "canaries promoted in Nomad: the apply timeout counts again", "apply_timeout", timeout)
	}
}

// health is what applyHealth makes of the job version nops applied.
type health int

const (
	healthWaiting health = iota // neither healthy nor failed: look again next cycle
	healthHealthy
	healthFailed
	// healthAwaitingPromotion: the Nomad deployment is running, its canaries are
	// placed and healthy, and it waits for a person to promote them.
	healthAwaitingPromotion
	// healthPromoted: the Nomad deployment is running and its canaries have been
	// promoted; the rest of the rollout is Nomad's.
	healthPromoted
)

// applyHealth decides whether the job version nops applied is healthy: via
// its Nomad deployment when there is one tracking exactly that apply, else
// via the allocations of that job version (a batch job, or an update stanza
// that produces no Nomad deployment): every one complete for a batch or
// sysbatch job without nops_healthy = "running", running for minRunning or
// complete for any other, once Nomad has placed the
// whole version (for a system or sysbatch job, on the nodes with room for
// it). healthWaiting means neither healthy nor failed; reason says why for
// healthFailed, for healthHealthy how many allocations Nomad replaced on the
// way and which nodes had no room, if any, and for healthWaiting what no node
// has room for, if that is what it waits for.
//
// A live index that moved after the register while a fresh plan of the
// deployment's spec, with the live counts of the groups with a scaling block,
// shows nothing to apply is a scale: the applied index moves to it, saved
// before the check goes on, and the allocations of the scales count with
// those of the version nops registered. A scale moves the allocations still
// running to its version, and leaves those that ended at theirs.
func (e *Engine) applyHealth(ctx context.Context, log *slog.Logger, d *store.Deployment) (health, string, error) {
	dep, err := e.nomad.LatestDeployment(ctx, d.Namespace, d.JobID)
	if err != nil {
		return healthWaiting, "", err
	}
	if dep != nil && dep.JobModifyIndex == d.AppliedIndex {
		switch dep.Status {
		case api.DeploymentStatusSuccessful:
			return e.perNodeHealthy(ctx, d)
		case api.DeploymentStatusFailed, api.DeploymentStatusCancelled:
			reason := fmt.Sprintf("nomad deployment %s: %s", dep.Status, dep.StatusDescription)
			if Rerun(d) && dep.Status == api.DeploymentStatusFailed {
				reason += ". A failed Nomad deployment doesn't restart: " + restartAdvice
			}
			return healthFailed, reason, nil
		case api.DeploymentStatusRunning:
			job, err := parseJobSpec(d)
			if err != nil {
				return healthWaiting, "", err
			}
			return canaryHealth(dep, job), "", nil
		default:
			return healthWaiting, "", nil
		}
	}

	live, err := e.nomad.Job(ctx, d.Namespace, d.JobID)
	if err != nil {
		return healthWaiting, "", err
	}
	// The allocations of the live version are ours only while the live job is
	// still the one nops registered: after an outside edit (for instance while
	// nops was down) they belong to someone else's spec.
	if liveIndex := derefUint64(live.JobModifyIndex); liveIndex != d.AppliedIndex {
		scaled, err := e.scaledSinceRegister(ctx, d, live)
		if err != nil {
			return healthWaiting, "", err
		}
		if !scaled {
			return healthFailed, fmt.Sprintf("job modified outside nops while waiting for health (live index %d, applied %d)",
				liveIndex, d.AppliedIndex), nil
		}
		if moved, err := e.moveAppliedIndex(ctx, log, d, liveIndex); !moved {
			return healthWaiting, "", err
		}
	}
	if neverHasAllocations(live) {
		return healthHealthy, "", nil // registered at the applied index: nothing to wait for
	}
	// Without a registered version on record (a deployment registered before
	// it was), the live version is the registered one: the index has not moved.
	version := derefUint64(live.Version)
	if d.AppliedVersion != nil {
		version = *d.AppliedVersion
	}
	allocs, err := e.nomad.Allocations(ctx, d.Namespace, d.JobID)
	if err != nil {
		return healthWaiting, "", err
	}
	ours := allocsOf(live, allocs, version)
	if len(ours) == 0 {
		if Rerun(d) {
			return e.unplacedRerun(ctx, d, live, version)
		}
		return healthWaiting, "", nil // scheduling not done yet
	}
	evals, err := e.nomad.Evaluations(ctx, d.Namespace, d.JobID)
	if err != nil {
		return healthWaiting, "", err
	}
	// A failed or lost allocation is what Nomad makes of it: replaced, its
	// replacement counts in its place; rescheduled after a delay, it is waited
	// for; neither, it fails the apply once Nomad has no evaluation left that
	// could still reschedule it. A blocked evaluation can place the
	// replacement of a lost allocation, but never reschedules a failed one:
	// Nomad does that through a follow-up evaluation.
	//
	// A system or sysbatch job runs on every node with room for it, as its
	// Nomad deployment counts it: a node with no room blocks an evaluation
	// for as long as it stays full, and the version is whole without it.
	perNode := runsPerNode(live)
	blocked := evals.Blocked && !perNode
	var replaced, rescheduling int
	var failed, lost *nomadx.Alloc
	for i, a := range ours {
		if a.ClientStatus != "failed" && a.ClientStatus != "lost" {
			continue
		}
		switch {
		case a.NextAllocation != "":
			replaced++
		case a.FollowupEvalID != "":
			rescheduling++
		case a.ClientStatus == "failed" && failed == nil:
			failed = &ours[i]
		case a.ClientStatus == "lost" && lost == nil:
			lost = &ours[i]
		}
	}
	switch {
	case failed != nil && !evals.Pending:
		return healthFailed, failed.Failure, nil
	case lost != nil && !evals.Pending && !blocked:
		return healthFailed, lost.Failure, nil
	case failed != nil || lost != nil || rescheduling > 0:
		return healthWaiting, evals.NoRoom, nil // Nomad has yet to decide on it
	case blocked:
		return healthWaiting, evals.NoRoom, nil // part of the version waits for room
	}
	spec, err := parseJobSpec(d)
	if err != nil {
		return healthWaiting, "", err
	}
	toCompletion := runsToCompletion(live) && meta.ParseJob(spec).Healthy != meta.HealthyRunning
	poststop := poststopTasks(live)
	for _, a := range ours {
		if a.NextAllocation != "" || a.ClientStatus == "complete" {
			continue
		}
		if a.ClientStatus != "running" || toCompletion {
			return healthWaiting, evals.NoRoom, nil // still starting, or still running a batch
		}
		if since := runningSince(a, poststop[a.TaskGroup]); since.IsZero() || e.now().Sub(since) < minRunning {
			return healthWaiting, evals.NoRoom, nil // not running long enough yet
		}
	}
	reason := ""
	switch {
	case replaced == 1:
		reason = "healthy after Nomad replaced 1 failed or lost allocation"
	case replaced > 1:
		reason = fmt.Sprintf("healthy after Nomad replaced %d failed or lost allocations", replaced)
	}
	if perNode && evals.NoRoom != "" {
		if reason == "" {
			reason = "healthy"
		}
		reason += ", but " + evals.NoRoom
	}
	return healthHealthy, reason, nil
}

// restartAdvice is how a person gets a rollout that failed in Nomad to start
// again: a retry registers nothing while the failed version is the live job.
const restartAdvice = "push a new spec, or revert the job in Nomad and retry"

// allocsOf are the allocations of the live job that count for the health of
// version: the ones placed for it or for a scale after it. One that Nomad
// stopped counts only for a job that runs to completion: for any other,
// complete then says that it no longer serves, like the canary of a failed
// rollout, which can outlive its Nomad deployment.
func allocsOf(live *api.Job, allocs []nomadx.Alloc, version uint64) []nomadx.Alloc {
	var out []nomadx.Alloc
	for _, a := range allocs {
		stopped := a.ClientStatus == "complete" &&
			(a.DesiredStatus == api.AllocDesiredStatusStop || a.DesiredStatus == api.AllocDesiredStatusEvict)
		if a.JobVersion < version || (stopped && !runsToCompletion(live)) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// unplacedRerun is the health of a rerun with no allocation of its version. It
// registered nothing, so no evaluation of its own is on the way: unless one is
// pending or blocked, nothing will place the version. The allocations are read
// again after the evaluations, which may have placed them since the first read.
func (e *Engine) unplacedRerun(ctx context.Context, d *store.Deployment, live *api.Job, version uint64) (health, string, error) {
	evals, err := e.nomad.Evaluations(ctx, d.Namespace, d.JobID)
	if err != nil {
		return healthWaiting, "", err
	}
	if evals.Pending || evals.Blocked {
		return healthWaiting, evals.NoRoom, nil
	}
	allocs, err := e.nomad.Allocations(ctx, d.Namespace, d.JobID)
	if err != nil {
		return healthWaiting, "", err
	}
	if len(allocsOf(live, allocs, version)) > 0 {
		return healthWaiting, "", nil
	}
	advice := restartAdvice
	if runsToCompletion(live) {
		advice = "push a new spec" // a revert would run the earlier version again
	}
	return healthFailed, "Nomad has no allocation of this version and no evaluation to place one: " + advice, nil
}

// runningSince is since when every task of an allocation that has not
// finished well has been running without a restart, as the client's clock
// says: the latest of their starts and restarts. Zero while one of them is not
// running. A task that finished without failing, like a prestart task, does
// not count, nor one of leftOut.
func runningSince(a nomadx.Alloc, leftOut map[string]bool) time.Time {
	var since time.Time
	for name, t := range a.Tasks {
		switch {
		case leftOut[name], t.State == taskDead && !t.Failed:
			continue
		case t.State != taskRunning:
			return time.Time{}
		}
		for _, at := range []time.Time{t.StartedAt, t.LastRestart} {
			if at.After(since) {
				since = at
			}
		}
	}
	return since
}

// poststopTasks are the poststop tasks of each group of a job: Nomad keeps
// them pending until the other tasks of the allocation stop.
func poststopTasks(job *api.Job) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, g := range job.TaskGroups {
		if g == nil || g.Name == nil {
			continue
		}
		for _, t := range g.Tasks {
			if t == nil || t.Lifecycle == nil || t.Lifecycle.Hook != api.TaskLifecycleHookPoststop {
				continue
			}
			if out[*g.Name] == nil {
				out[*g.Name] = map[string]bool{}
			}
			out[*g.Name][t.Name] = true
		}
	}
	return out
}

// The states of a task, which the api package has no constants for.
const (
	taskRunning = "running"
	taskDead    = "dead"
)

// minRunning is how long the tasks of an allocation run without a restart
// before it counts as running, when no Nomad deployment decides it: Nomad's
// default min_healthy_time.
const minRunning = 10 * time.Second

// perNodeHealthy is the health of d once its Nomad deployment is successful.
// A system job's deployment leaves out the nodes with no room for it: the
// reason names them, as the allocations path does.
func (e *Engine) perNodeHealthy(ctx context.Context, d *store.Deployment) (health, string, error) {
	job, err := parseJobSpec(d)
	if err != nil {
		return healthWaiting, "", err
	}
	if !runsPerNode(job) {
		return healthHealthy, "", nil
	}
	evals, err := e.nomad.Evaluations(ctx, d.Namespace, d.JobID)
	if err != nil {
		return healthWaiting, "", err
	}
	if evals.NoRoom == "" {
		return healthHealthy, "", nil
	}
	return healthHealthy, "healthy, but " + evals.NoRoom, nil
}

// scaledSinceRegister reports whether the live job, whose index moved since
// d's register, is still d's spec but for the counts of its groups with a
// scaling block: a fresh plan of the spec with the live counts shows nothing
// to apply. A deployment registered before its version was recorded has no
// way to count the allocations of a scale, and any move is an edit.
func (e *Engine) scaledSinceRegister(ctx context.Context, d *store.Deployment, live *api.Job) (bool, error) {
	if d.AppliedVersion == nil {
		return false, nil
	}
	job, err := parseJobSpec(d)
	if err != nil {
		return false, err
	}
	if job, err = substituteScalingCounts(job, live); err != nil {
		return false, err
	}
	plan, err := e.nomad.Plan(ctx, job)
	if err != nil {
		return false, err
	}
	return plan.Diff == nil || plan.Diff.Type == "None", nil
}

// moveAppliedIndex moves d's applied index to the live index `to` after a
// scale, persisted before the wait for health goes on (invariant 7), and
// reports whether it did. A conflict (the deployment moved on meanwhile) is
// logged and skipped, like a transition's.
func (e *Engine) moveAppliedIndex(ctx context.Context, log *slog.Logger, d *store.Deployment, to uint64) (bool, error) {
	if err := e.store.MoveAppliedIndex(ctx, d.ID, d.AppliedIndex, to); err != nil {
		if errors.Is(err, store.ErrStateConflict) {
			log.WarnContext(ctx, "applied index move skipped", "error", err)
			return false, nil
		}
		return false, fmt.Errorf("move applied index of %s: %w", d.ID, err)
	}
	log.InfoContext(ctx, "live job scaled while waiting for health: deployment kept at the new index", "from", d.AppliedIndex, "to", to)
	d.AppliedIndex = to
	return true, nil
}

// canaryHealth is the verdict on a running Nomad deployment of the job nops
// registered, for the groups that have canaries a person has to promote (a
// group with auto_promote promotes them itself, and is Nomad's to finish):
// healthAwaitingPromotion once every one of them has all its canaries placed
// and healthy and none is promoted yet, healthPromoted once they are promoted,
// else healthWaiting (the canaries are still starting, or there are none).
func canaryHealth(dep *api.Deployment, job *api.Job) health {
	manual := 0
	promoted := 0
	ready := 0
	for _, g := range job.TaskGroups {
		if g == nil || g.Name == nil {
			continue
		}
		st := dep.TaskGroups[*g.Name]
		if st == nil || st.DesiredCanaries == 0 || autoPromotes(job, g) {
			continue
		}
		manual++
		switch {
		case st.Promoted:
			promoted++
		case len(st.PlacedCanaries) >= st.DesiredCanaries && st.HealthyAllocs >= st.DesiredCanaries:
			ready++
		}
	}
	switch {
	case manual == 0:
		return healthWaiting
	case promoted == manual:
		return healthPromoted
	case ready+promoted == manual:
		return healthAwaitingPromotion
	}
	return healthWaiting
}

// autoPromotes reports whether Nomad promotes the canaries of a group by
// itself. The job comes canonicalized from Nomad, which merges the job-level
// update into the group's, so the group's own is the one that counts; the
// job's is only a fallback for a spec that was not canonicalized.
func autoPromotes(job *api.Job, g *api.TaskGroup) bool {
	u := g.Update
	if u == nil {
		u = job.Update
	}
	return u != nil && u.AutoPromote != nil && *u.AutoPromote
}

// runsToCompletion reports whether a job's allocations end once their work is
// done (batch and sysbatch): one still running can still fail, so only a
// complete one is healthy.
func runsToCompletion(job *api.Job) bool {
	if job.Type == nil {
		return false
	}
	return *job.Type == api.JobTypeBatch || *job.Type == api.JobTypeSysbatch
}

// runsPerNode reports whether a job places one allocation on each eligible
// node (system, sysbatch) rather than a count of them.
func runsPerNode(job *api.Job) bool {
	if job.Type == nil {
		return false
	}
	return *job.Type == api.JobTypeSystem || *job.Type == api.JobTypeSysbatch
}

// neverHasAllocations reports whether a job has no allocation of its own to
// wait for: a periodic job only spawns child jobs, a parameterized one waits to
// be dispatched, and a job whose groups all have count 0 places nothing. Once
// registered it is healthy: the allocations path would wait for one that never
// comes and fail the deployment at the apply timeout.
func neverHasAllocations(job *api.Job) bool {
	if job.IsPeriodic() || job.IsParameterized() {
		return true
	}
	if len(job.TaskGroups) == 0 {
		return false
	}
	for _, g := range job.TaskGroups {
		if g == nil || g.Count == nil || *g.Count > 0 {
			return false
		}
	}
	return true
}

// Approve moves a pending_approval deployment forward: pre_hook if the
// target spec declares nops_pre_hook, else applying. It refuses without
// touching Nomad or the store if specHash no longer matches the deployment's
// current one (invariant 3), or if its job is not among the managed jobs of the
// last detection cycle (ErrNotInRepo): a broken file elsewhere suspends the
// removal of a job's deployments, so the deployment of a job git no longer has
// can still be pending, and approving it would register that job. It refuses
// (ErrNomadError) while the last cycle could not read or plan the job in Nomad:
// nothing checked the deployment against git and the live job. It also
// refuses (ErrPaused) while the job is paused: the deployment stays
// pending_approval and can be approved once the job is resumed.
func (e *Engine) Approve(ctx context.Context, id, specHash, actor string) error {
	if actor == "" {
		return errors.New("approve: actor is required")
	}
	d, err := e.store.GetDeployment(ctx, id)
	if err != nil {
		return fmt.Errorf("approve %s: %w", id, err)
	}
	if d.State != store.StatePendingApproval {
		return fmt.Errorf("approve %s: not pending approval (state is %s)", id, d.State)
	}
	if d.SpecHash != specHash {
		return fmt.Errorf("approve %s: %w", id, ErrStaleApproval)
	}
	obs, ok := e.observation(jobKey{d.Namespace, d.JobID})
	if !ok {
		return fmt.Errorf("approve %s: %w", id, ErrNotInRepo)
	}
	if obs.NomadError != "" {
		return fmt.Errorf("approve %s: %w: %s", id, ErrNomadError, obs.NomadError)
	}
	hold, err := e.pauseOf(ctx, d.Namespace, d.JobID)
	if err != nil {
		return fmt.Errorf("approve %s: %w", id, err)
	}
	if hold != nil {
		return fmt.Errorf("approve %s: %w: %s", id, ErrPaused, hold.Reason)
	}
	job, err := parseJobSpec(d)
	if err != nil {
		return fmt.Errorf("approve %s: %w", id, err)
	}
	next := nextAfterDecision(d, job)
	t := store.Transition{From: d.State, Actor: actor, Message: "approved", DecidedBy: actor}
	if err := e.store.Transition(ctx, id, next, t); err != nil {
		return fmt.Errorf("approve %s: %w", id, err)
	}
	e.log.InfoContext(ctx, "deployment approved", "deployment_id", id, "actor", actor, "to", next)
	return nil
}

// ErrNotWaitingForPromotion is returned by Promote when the deployment is not
// waiting for its canaries to be promoted, as Nomad reports it now: it moved on,
// or someone else promoted them since the page was rendered.
var ErrNotWaitingForPromotion = errors.New("the deployment is not waiting for a canary promotion")

// Promote promotes the canaries of the Nomad deployment an applying deployment
// waits on (see docs/archive/engine-apply.md, decision 11). It is a human's
// action, not a register: it changes no spec, so plan and CAS do not apply. It
// refuses, without touching Nomad, unless the deployment is applying, was seen
// waiting for a promotion and is still waiting for it in Nomad now: the Nomad
// deployment tracks the applied index and canaryHealth says its canaries are
// healthy and not promoted. Who asked is on record (an event) before Nomad is
// asked (invariant 7); the apply loop then sees the promoted canaries and
// restarts the apply timeout as for any promotion.
func (e *Engine) Promote(ctx context.Context, id, actor string) error {
	if actor == "" {
		return errors.New("promote: actor is required")
	}
	d, err := e.store.GetDeployment(ctx, id)
	if err != nil {
		return fmt.Errorf("promote %s: %w", id, err)
	}
	if !e.managedNS[d.Namespace] {
		return fmt.Errorf("promote %s: %w", id, store.ErrNotFound)
	}
	if d.State != store.StateApplying || d.PromotionWaitSince.IsZero() || !d.PromotedAt.IsZero() {
		return fmt.Errorf("promote %s: %w", id, ErrNotWaitingForPromotion)
	}
	job, err := parseJobSpec(d)
	if err != nil {
		return fmt.Errorf("promote %s: %w", id, err)
	}
	dep, err := e.nomad.LatestDeployment(ctx, d.Namespace, d.JobID)
	if err != nil {
		return fmt.Errorf("promote %s: %w", id, err)
	}
	if dep == nil || dep.JobModifyIndex != d.AppliedIndex || dep.Status != api.DeploymentStatusRunning ||
		canaryHealth(dep, job) != healthAwaitingPromotion {
		return fmt.Errorf("promote %s: %w", id, ErrNotWaitingForPromotion)
	}

	if err := e.store.MarkPromotionRequested(ctx, id, actor); err != nil {
		return fmt.Errorf("promote %s: %w", id, err)
	}
	if err := e.nomad.PromoteDeployment(ctx, d.Namespace, dep.ID); err != nil {
		e.log.ErrorContext(ctx, "promote canaries", "deployment_id", id, "job", d.JobID, "namespace", d.Namespace,
			"nomad_deployment", dep.ID, "actor", actor, "error", err)
		return fmt.Errorf("promote %s: %w", id, err)
	}
	e.log.InfoContext(ctx, "canaries promoted", "deployment_id", id, "job", d.JobID, "namespace", d.Namespace,
		"nomad_deployment", dep.ID, "actor", actor)
	// Nomad promotes before it answers. The page the person is sent back to
	// reads the deployment: record the promotion now rather than when the next
	// apply cycle sees it, which it then records no second time. The canaries
	// are promoted either way, so a failed write is the apply loop's to redo,
	// and a deployment the apply loop already moved on has nothing to record.
	switch wrote, err := e.store.MarkPromoted(ctx, id); {
	case errors.Is(err, store.ErrStateConflict):
	case err != nil:
		e.log.ErrorContext(ctx, "record the promotion of the canaries", "deployment_id", id, "error", err)
	case wrote:
		e.log.InfoContext(ctx, "canaries promoted in Nomad: the apply timeout counts again", "deployment_id", id,
			"apply_timeout", e.applyTimeoutOf(job))
	}
	return nil
}

// Reject moves a pending_approval deployment to rejected.
func (e *Engine) Reject(ctx context.Context, id, actor string) error {
	if actor == "" {
		return errors.New("reject: actor is required")
	}
	d, err := e.store.GetDeployment(ctx, id)
	if err != nil {
		return fmt.Errorf("reject %s: %w", id, err)
	}
	if d.State != store.StatePendingApproval {
		return fmt.Errorf("reject %s: not pending approval (state is %s)", id, d.State)
	}
	t := store.Transition{From: d.State, Actor: actor, Message: "rejected", DecidedBy: actor}
	if err := e.store.Transition(ctx, id, store.StateRejected, t); err != nil {
		return fmt.Errorf("reject %s: %w", id, err)
	}
	e.log.InfoContext(ctx, "deployment rejected", "deployment_id", id, "actor", actor)
	e.kickDetection() // the job is now blocked, which the last cycle does not know
	return nil
}
