package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/forge"
	"github.com/steading-ai/mill/internal/gateway"
	"github.com/steading-ai/mill/internal/skift"
)

// The daemon is the loop, not a scheduler.
//
// docs/architecture.md §"One binary, two faces": there is no scheduler and
// no event consumer. Readiness is skift's, derived, so there is no "node
// became ready" event to subscribe to; a worker asking for work *is* the
// scheduling. The whole of `mill work` is therefore `ClaimNext --wait`, hand
// what comes back to the same [Runner] `mill run` uses, repeat.
//
// Concurrency is a cap and nothing more. One is O0's value: a semaphore
// taken before the claim, so a lease is never held on work there is no slot
// to run. Above one the code works and nothing here places a run — no
// worktree pools, no affinity — because skift already orders the ready set
// and a second worker on another host is the design's answer to wanting more
// throughput.

const (
	// DefaultWait is how long one ClaimNext blocks for work. Skift polls
	// its ready set at most a second apart inside that wait, so a node that
	// becomes ready is claimed about as fast as it became ready, and an
	// idle worker makes one request a minute rather than a busy loop.
	DefaultWait = time.Minute
	// DefaultConcurrency is how many runs a worker drives at once.
	DefaultConcurrency = 1
	// DefaultStopGrace is how long a stopping worker gives its runs to
	// reach a boundary before a second stop kills them.
	DefaultStopGrace = 30 * time.Second
	// BackoffBase is a node's wait after the first claim the worker could
	// not open, doubled on every consecutive one and capped at BackoffCap.
	// This is the safety net for refusals that are not deterministic enough
	// to Hold (docs/sandbox.md §Reconciliation): it does not need to match
	// the lease TTL, only to stop a bad node from being reclaimed as fast as
	// skift's round-robin will hand it back (mill#39).
	BackoffBase = time.Second
	// BackoffCap bounds BackoffBase's doubling.
	BackoffCap = 5 * time.Minute
	// backoffSlice is the longest one pass of the claim loop sleeps while a
	// node is within its backoff window. A node's own window can run to
	// BackoffCap, but the loop never sleeps past this slice in one go, so a
	// different, unrelated node's readiness is never starved behind one
	// node's backoff (mill#39).
	backoffSlice = time.Second
	// upstreamProbeInterval is how long the worker waits between probes
	// while an outage names no reset to wait for instead (mill#63).
	upstreamProbeInterval = 30 * time.Second
)

// ErrKilled ends the worker, or a [Single], when it was stopped a second
// time inside the grace window: the steps in flight were killed rather than
// let stop, so the process exits non-zero even though the operator asked for
// it.
var ErrKilled = errors.New("killed; what was running was stopped mid-step")

// Startup is what a worker does to its host before it claims anything, in
// this order: reconcile, then evict (docs/sandbox.md §Reconciliation,
// §Eviction). The machine backend implements it — machines against the
// ledger's live runs, leftovers, the scratch sweeps, then the caches and
// images eviction ranks — and the local backend has nothing to do at start.
//
// A reconciliation that cannot run stops the worker before its first claim:
// a host whose machines cannot be told from its live runs is not one to
// start runs on. An eviction that fails is logged and the worker goes on,
// because a cache that was not evicted is a cache that is still there.
type Startup interface {
	// Reconcile is the pass over the host, recorded in the ledger.
	Reconcile(ctx context.Context) error
	// Evict runs eviction, after reconciliation.
	Evict(ctx context.Context) error
}

// WorkerOptions is everything a worker is built from.
type WorkerOptions struct {
	// Runner drives every claim. Its skift client's own project, if any, is
	// only the fallback [Runner.repository] and a bare reference resolve
	// against; the claim itself carries Projects, and every write the claim
	// leads to goes through the client [Runner.drive] scopes to the project
	// the claim actually landed in.
	Runner *Runner
	// Projects is the filter every claim carries. Empty claims from every
	// project the worker's principal may read.
	Projects []string
	// Startup is run once, before the first claim. Nil does nothing at
	// start, which is the local backend.
	Startup Startup
	// Labels is the label filter every claim carries. A node must hold all
	// of them. Empty claims any node of the project.
	Labels []string
	// ClaimCommand, when set, is asked before every claim whether to make
	// it. Nil claims without asking.
	ClaimCommand *ClaimCommand
	// ClaimInterval is how long the worker waits after the claim command
	// says no. Zero takes [DefaultClaimInterval].
	ClaimInterval time.Duration
	// Concurrency caps the runs in flight. Zero takes
	// [DefaultConcurrency].
	Concurrency int
	// Wait is how long one claim blocks for work. Zero takes
	// [DefaultWait]; skift clamps it to five minutes.
	Wait time.Duration
	// SweepInterval is how long the worker goes between sweeps of the
	// ledger against skift (docs/ledger.md §Sweep). Zero takes
	// [DefaultSweepInterval].
	SweepInterval time.Duration
	// Out is where the worker's own progress is written.
	Out io.Writer
	// Log is where diagnostics go. Nil discards them.
	Log *slog.Logger
}

// Worker is `mill work`: the claim loop.
type Worker struct {
	options  WorkerOptions
	slots    chan struct{}
	draining chan struct{}
	once     sync.Once
	// lastSweep is when the ledger was last swept against skift. Touched
	// on the claim loop alone.
	lastSweep time.Time
	// inFlight is every node this process is driving, by id, to a
	// RunningNode carrying what Probe reports of it. The sweep leaves those
	// alone whatever skift says of them: the run's own goroutine is the one
	// that writes its ending.
	inFlight sync.Map
	// killed records that a run was still in flight when the kill context
	// was cancelled, which is the only thing that makes a stop non-zero.
	// The grace window elapsing after the last run has already stopped is
	// an ordinary shutdown.
	killed atomic.Bool
	// loggedNoRepo is every project already warned about having no
	// repository. A worker claiming across many projects holds each node
	// that fails on this the same as any other, but the same broken project
	// saying so on every claim is noise a person has already been told once.
	loggedNoRepo sync.Map
	// backoffMu guards backoff.
	backoffMu sync.Mutex
	// backoff is every node this worker currently owes a wait, by node id:
	// the general safety net for a claim it could not open (mill#39). A
	// node a deterministic refusal already Held is not claimed again
	// regardless, so an entry surviving here past that point is only ever
	// consulted if the Hold write itself failed.
	backoff map[string]*nodeBackoff
	// outageMu guards outage.
	outageMu sync.Mutex
	// outage is the upstream refusal this worker is currently waiting out,
	// recorded so State and Outage report the same fact [waitOutUpstream]
	// is looping on, not a value only its own stack frame holds (mill#63).
	outage *gateway.UpstreamRefusal
	// claimMu guards claimHold.
	claimMu sync.Mutex
	// claimHold is the claim command's last answer.
	claimHold claimAnswer
}

// RunningNode is what Probe reports of one node this worker is driving.
//
// NodeRef, not a run id, is what is stored here: the run a claim opens is
// not created until [Runner.openRun] runs inside drive, after spawn has
// already returned, so no run id exists yet at the one place this is
// populated. Probe resolves NodeRef to the live run and its current step
// itself (WorkerServiceConfig's Store, an Inspect by node ref) when it needs
// one.
type RunningNode struct {
	NodeRef string
}

// nodeBackoff is one node's current refusal streak: until is when the
// worker may claim it for real again, and wait is the delay that reached
// it, doubled on the streak's next refusal and dropped on a real takeover.
type nodeBackoff struct {
	until time.Time
	wait  time.Duration
}

// NewWorker builds a worker, applying the defaults. Every run it drives
// watches its stop channel, so one stop reaches every run in flight.
func NewWorker(options WorkerOptions) (*Worker, error) {
	if options.Runner == nil {
		return nil, errors.New("work: no runner to claim with")
	}
	if options.Concurrency <= 0 {
		options.Concurrency = DefaultConcurrency
	}
	if options.Wait <= 0 {
		options.Wait = DefaultWait
	}
	if options.ClaimInterval <= 0 {
		options.ClaimInterval = DefaultClaimInterval
	}
	if options.SweepInterval <= 0 {
		options.SweepInterval = DefaultSweepInterval
	}
	if options.Log == nil {
		options.Log = slog.New(slog.DiscardHandler)
	}
	if options.Out == nil {
		options.Out = io.Discard
	}
	return &Worker{
		options:  options,
		slots:    make(chan struct{}, options.Concurrency),
		draining: make(chan struct{}),
		backoff:  make(map[string]*nodeBackoff),
	}, nil
}

// Drain asks the worker to stop claiming and every run in flight to reach a
// boundary and leave itself resumable, with no attempt aborted. It returns at
// once; [Worker.Run] is what reports that the last run is done. Draining
// twice is not an error.
func (w *Worker) Drain() {
	w.once.Do(func() { close(w.draining) })
}

// Run claims and drives until the worker is stopped.
//
// ctx is the kill: cancelling it does not ask, it ends the sessions in
// flight and returns [ErrKilled]. The graceful stop is [Worker.Drain].
func (w *Worker) Run(ctx context.Context) error {
	if err := w.start(ctx); err != nil {
		return err
	}
	// A claim is a blocking request that may have most of a minute left to
	// run, and a worker asked to stop must not spend it waiting for work it
	// would refuse. The claim, and the claim command before it, therefore
	// run under a context of their own, which a stop ends; the runs already
	// in flight are untouched by it.
	claiming, endClaims := context.WithCancel(ctx)
	defer endClaims()
	go func() {
		select {
		case <-w.draining:
			endClaims()
		case <-claiming.Done():
		}
	}()

	var wg sync.WaitGroup
	if err := w.reclaim(ctx, claiming, &wg); err != nil {
		wg.Wait()
		return err
	}
	err := w.claim(ctx, claiming, &wg)
	wg.Wait()
	if err == nil && w.killed.Load() {
		return ErrKilled
	}
	return err
}

// start is what precedes the first claim: the sweep of the ledger against
// skift, then the host's reconciliation, then eviction, in that order and
// all before any lease is taken (docs/ledger.md §Sweep, docs/sandbox.md
// §Reconciliation). The sweep goes first so the host's pass sees the
// ledger's truth: a run the sweep has just failed is no longer live, and
// the machine it could not reach is an orphan and its directory a leftover
// in the very next step.
//
// A ledger that cannot be swept stops the worker the way a host that
// cannot be reconciled does: both are the store or skift not answering,
// and neither is a state to claim work in.
func (w *Worker) start(ctx context.Context) error {
	if err := w.sweep(ctx); err != nil {
		return fmt.Errorf("work: sweep before claiming: %w", err)
	}
	// A seal that fails is a warning, not a reason to stop: the live file
	// it left behind is safe to retry at the next start.
	if err := w.options.Runner.SealOrphans(ctx); err != nil {
		w.options.Log.Warn("sealing orphaned activity files at start", "error", err)
	}
	if w.options.Startup == nil {
		return nil
	}
	if err := w.options.Startup.Reconcile(ctx); err != nil {
		return fmt.Errorf("work: reconcile before claiming: %w", err)
	}
	if err := w.options.Startup.Evict(ctx); err != nil {
		w.options.Log.Warn("eviction at start", "error", err)
	}
	return nil
}

// sweep runs one pass of the ledger sweep and prints its findings, one line
// each, then one pass of the retention sweep beside it — both worker
// start and this same interval-gated call are their shared trigger points
// (docs/activity.md §Lifecycle "Retention"). The pass is timed from its
// start whatever it returned, so a ledger that will not answer is asked
// again at the interval and not at every claim.
func (w *Worker) sweep(ctx context.Context) error {
	w.lastSweep = time.Now()
	report, err := w.options.Runner.Sweep(ctx, w.driving, w.options.Projects)
	for _, finding := range report.Findings {
		w.printf("sweep: %s\n", finding)
	}
	if _, retErr := w.options.Runner.SweepRetention(ctx); retErr != nil {
		w.options.Log.Warn("sweeping retention", "error", retErr)
	}
	return err
}

// driving reports whether this process is driving the node right now.
func (w *Worker) driving(nodeID string) bool {
	_, ok := w.inFlight.Load(nodeID)
	return ok
}

// backoffRemaining reports how long is left of a node's current backoff
// window, if it is in one. A window that has already elapsed is treated as
// none: the node is due, whether or not the entry has been swept out yet.
func (w *Worker) backoffRemaining(nodeID string) (time.Duration, bool) {
	w.backoffMu.Lock()
	defer w.backoffMu.Unlock()
	b, ok := w.backoff[nodeID]
	if !ok {
		return 0, false
	}
	remaining := time.Until(b.until)
	if remaining <= 0 {
		return 0, false
	}
	return remaining, true
}

// backoffRefused starts or extends a node's backoff window after a claim
// the worker could not open, doubling the previous wait up to BackoffCap.
// It is only ever called once per actual refusal — [Worker.claim] never
// hands a node to [Worker.drive] while it is still within a window — so the
// caller's one log line per call is already one per refusal, not per cycle.
func (w *Worker) backoffRefused(nodeID string) time.Duration {
	w.backoffMu.Lock()
	defer w.backoffMu.Unlock()
	b, ok := w.backoff[nodeID]
	if !ok {
		b = &nodeBackoff{wait: BackoffBase}
		w.backoff[nodeID] = b
	} else {
		b.wait = min(b.wait*2, BackoffCap)
	}
	b.until = time.Now().Add(b.wait)
	return b.wait
}

// backoffCleared drops a node's backoff streak: a real takeover happened,
// so whatever it owed before is paid.
func (w *Worker) backoffCleared(nodeID string) {
	w.backoffMu.Lock()
	defer w.backoffMu.Unlock()
	delete(w.backoff, nodeID)
}

// sweepIfDue makes the sweep on the claim loop's own cadence rather than a
// timer of its own: a busy worker passes here between runs, an idle one
// every Wait, one the claim command holds every ClaimInterval, and each
// sweeps once the interval has elapsed. It runs under the kill context, not
// the claim's, so a graceful stop does not cut a pass off mid-write. A pass
// that fails is a warning here and a retry at the next interval, because a
// run stranded a little longer costs nothing and a worker that stopped
// claiming over it would.
func (w *Worker) sweepIfDue(ctx context.Context) {
	if !sweepDue(w.lastSweep, w.options.SweepInterval, time.Now()) {
		return
	}
	if err := w.sweep(ctx); err != nil {
		w.options.Log.Warn("sweeping the ledger against skift", "error", err)
	}
}

// claim is the loop itself: a slot, a claim, a run, repeat.
func (w *Worker) claim(ctx, claiming context.Context, wg *sync.WaitGroup) error {
	for {
		// Checked before the select below rather than only in it: once
		// draining is closed both of its cases are ready, and a select
		// would take either.
		if w.isDraining() || ctx.Err() != nil {
			return nil
		}

		// A process-wide outage the gateway itself observed (mill#63): no
		// ready node is claimed while every request to the upstream would
		// only be refused. w.waitOutUpstream loops until it clears, a drain
		// starts, or the worker is killed, so the loop below either goes
		// straight back to the top with the outage gone, or returns having
		// been told to stop.
		if gw := w.options.Runner.options.Gateway; gw != nil {
			if outage := gw.Outage(); outage != nil {
				if w.waitOutUpstream(ctx, gw, outage) {
					return nil
				}
				continue
			}
		}

		w.sweepIfDue(ctx)

		// The slot comes before the claim on purpose. A lease taken with
		// nowhere to run it is a node held out of everybody else's ready
		// set for no reason, and the worker would be heartbeating nothing.
		select {
		case w.slots <- struct{}{}:
		case <-w.draining:
			return nil
		case <-ctx.Done():
			return nil
		}

		// Asked with the slot already held, so the answer is as fresh as
		// the claim it allows.
		if !w.mayClaim(claiming, claimNew) {
			<-w.slots
			w.sleepBackoff(ctx, w.options.ClaimInterval)
			continue
		}

		runner := w.options.Runner
		claimed, err := runner.options.Skift.ClaimNext(claiming, w.options.Projects, w.options.Labels, w.options.Wait)
		if err != nil || claimed == nil {
			<-w.slots
			if err == nil || w.isDraining() || ctx.Err() != nil {
				continue
			}
			// Skift being unreachable is not something a worker can work
			// around; the unit restarts it. Reporting rather than
			// swallowing is what makes that restart happen.
			return fmt.Errorf("work: claim: %w", err)
		}

		// A claim that landed as the drain did. Give it straight back rather
		// than open a run only to stop it: nothing has been written yet, so
		// the node simply returns to the ready set.
		if w.releaseIfDraining(ctx, runner, claimed) {
			return nil
		}

		nodeID := claimed.Node.GetId()

		// A node still within its own backoff window (mill#39): give it
		// straight back, the same as the stop case above, and nothing is
		// written to the run either. The sleep is a bounded slice of the
		// window rather than all of it, so a node still backing off never
		// stalls an unrelated one that is ready right now; the loop simply
		// asks again; a window not yet elapsed is caught here again next
		// time this same node comes back off skift's round-robin.
		if wait, ok := w.backoffRemaining(nodeID); ok {
			ref := claimed.Node.GetReference()
			if err := runner.options.Skift.Release(ctx, claimed.Lease.GetId(),
				skiftv1.ReleaseReason_RELEASE_REASON_PREEMPTED,
				fmt.Sprintf("worker: backing off %s, %s left", ref, wait)); err != nil {
				w.options.Log.Warn("releasing a node still backing off", "node", ref, "error", err)
			}
			<-w.slots
			w.sleepBackoff(ctx, min(wait, backoffSlice))
			continue
		}

		w.spawn(ctx, wg, claimed)
	}
}

// spawn hands a claimed node to its own goroutine: the slot it took, and the
// inFlight entry the sweep reads, are released as it ends.
func (w *Worker) spawn(ctx context.Context, wg *sync.WaitGroup, claimed *skift.Claimed) {
	nodeID := claimed.Node.GetId()
	w.inFlight.Store(nodeID, RunningNode{NodeRef: claimed.Node.GetReference()})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() { <-w.slots }()
		defer w.inFlight.Delete(nodeID)
		w.drive(ctx, claimed)
	}()
}

// releaseIfDraining gives a claim straight back if it landed after the
// worker had already begun draining, and frees the slot it took: nothing
// has been written yet, so the node simply returns to the ready set.
func (w *Worker) releaseIfDraining(ctx context.Context, runner *Runner, claimed *skift.Claimed) bool {
	if !w.isDraining() {
		return false
	}
	ctx, cancel := stopping(ctx)
	defer cancel()
	if err := runner.options.Skift.Release(ctx, claimed.Lease.GetId(),
		skiftv1.ReleaseReason_RELEASE_REASON_PREEMPTED, "drain"); err != nil {
		w.options.Log.Warn("releasing a claim that landed as the worker began draining",
			"node", claimed.Node.GetReference(), "error", err)
	}
	<-w.slots
	return true
}

// reclaim claims this worker's own resumable runs before the first
// ClaimNext, oldest abort first, up to concurrency (docs/architecture.md
// §"Failure and stop", "Stop.", mill#44). Only slots reclaim leaves unfilled
// go to the ordinary claim loop afterward: it never waits for one, and a
// candidate no longer ready when its turn comes is skipped rather than
// failing the whole pass.
//
// A candidate outside w.options.Projects is left for ClaimNext, the same
// filter that governs everything else the worker claims. It is not filtered
// by w.options.Labels: a run this worker was already driving already passed
// that filter when it was first claimed.
//
// The claim command is asked before each candidate too. A "no" is waited out
// rather than skipped, so a restart at a bad time does not send the worker
// to new work ahead of its own.
//
// Only a ledger that cannot be listed stops the worker; a single candidate
// that cannot be claimed does not.
func (w *Worker) reclaim(ctx, claiming context.Context, wg *sync.WaitGroup) error {
	runner := w.options.Runner
	candidates, err := runner.Resumable(ctx)
	if err != nil {
		return fmt.Errorf("work: listing resumable runs before claiming: %w", err)
	}
	for _, c := range candidates {
		if w.isDraining() || ctx.Err() != nil {
			return nil
		}
		if len(w.options.Projects) > 0 && !slices.Contains(w.options.Projects, projectOf(c.NodeRef)) {
			continue
		}
		select {
		case w.slots <- struct{}{}:
		default:
			return nil
		}

		for !w.mayClaim(claiming, claimResume) {
			if w.isDraining() || ctx.Err() != nil {
				<-w.slots
				return nil
			}
			w.sweepIfDue(ctx)
			w.sleepBackoff(ctx, w.options.ClaimInterval)
		}

		claimed, err := runner.options.Skift.Scoped(projectOf(c.NodeRef)).Claim(ctx, c.NodeRef)
		if err != nil {
			<-w.slots
			w.options.Log.Warn("reclaiming a resumable run", "node", c.NodeRef, "error", err)
			continue
		}

		if w.releaseIfDraining(ctx, runner, claimed) {
			return nil
		}

		w.printf("resumed %s, last updated %s\n", claimed.Node.GetReference(), c.UpdatedAt.Format(time.RFC3339))
		w.spawn(ctx, wg, claimed)
	}
	return nil
}

// sleepBackoff waits out d, a slice of a node's backoff window or the pause
// after an outage probe or a refused claim, cut short by a drain or a kill so
// neither has to wait for it.
func (w *Worker) sleepBackoff(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-w.draining:
	case <-ctx.Done():
	}
}

// waitOutUpstream is the worker-wide breaker (mill#63): claiming stops the
// moment gw reports a process-wide outage, and does not resume until a probe
// shows the upstream answering again. It records the outage it is waiting
// out so State and Outage report the same fact this loop is acting on, and
// reports true when the wait ended in a drain or a kill rather than the
// outage clearing — the caller's cue to stop the claim loop outright instead
// of going back to claiming.
//
// The loop's exit condition is gw.Outage() == nil, not Probe returning no
// error: Probe can succeed at the transport level while the response it got
// was itself a refusal, and Outage is the one fact [clearUpstream] maintains
// across every path a 200 can arrive by, the probe's own included.
func (w *Worker) waitOutUpstream(ctx context.Context, gw Gateway, outage *gateway.UpstreamRefusal) bool {
	w.setOutage(outage)
	defer w.setOutage(nil)
	for {
		wait := upstreamProbeInterval
		if reset := outage.Reset; !reset.IsZero() {
			if until := time.Until(reset.Add(UpstreamResetMargin)); until > wait {
				wait = until
			}
		}
		w.sleepBackoff(ctx, wait)
		if ctx.Err() != nil || w.isDraining() {
			return true
		}
		if err := gw.Probe(ctx); err != nil {
			w.options.Log.Warn("probing the upstream while waiting out an outage", "error", err)
		}
		outage = gw.Outage()
		if outage == nil {
			return false
		}
		w.setOutage(outage)
	}
}

// setOutage records the outage waitOutUpstream is currently waiting out, or
// clears it, for State and Outage to read.
func (w *Worker) setOutage(outage *gateway.UpstreamRefusal) {
	w.outageMu.Lock()
	w.outage = outage
	w.outageMu.Unlock()
}

// drive runs one claimed node and decides what its ending means to the loop.
//
// Nothing a single run does stops the worker. A failed run has already
// released its lease and recorded why; a fenced one belongs to whoever
// fenced it out and is not this worker's to report. Either way the answer is
// the same: ask for more work.
func (w *Worker) drive(ctx context.Context, claimed *skift.Claimed) {
	ref := claimed.Node.GetReference()
	nodeID := claimed.Node.GetId()
	err := w.options.Runner.ExecuteClaimed(ctx, claimed, w.draining)
	if ctx.Err() != nil {
		w.killed.Store(true)
	}
	var missing *forge.NoVCSURLError
	switch {
	case err == nil:
		w.backoffCleared(nodeID)
	case errors.Is(err, ErrFenced):
		w.options.Log.Info("fenced out; the node belongs to another worker", "node", ref)
	case errors.As(err, &missing):
		if _, seen := w.loggedNoRepo.LoadOrStore(missing.Project, struct{}{}); !seen {
			w.options.Log.Warn("a project has no repository; nodes there are held rather than claimed",
				"project", missing.Project, "error", err)
		}
		// Backstop for a Hold write that itself failed (docs/sandbox.md
		// §Reconciliation, mill#39): the node ought to be out of every
		// ready set already, so this window is not expected to be
		// consulted, only to matter if that write was lost.
		w.backoffRefused(nodeID)
	case errors.Is(err, ErrCouldNotOpen):
		wait := w.backoffRefused(nodeID)
		w.options.Log.Warn("could not open a claimed node; backing off before reclaiming it",
			"node", ref, "wait", wait, "error", err)
	default:
		w.options.Log.Error("the run ended badly", "node", ref, "error", err)
		w.printf("%s: %v\n", ref, err)
	}
}

// isDraining reports whether a graceful stop has been asked for.
func (w *Worker) isDraining() bool {
	select {
	case <-w.draining:
		return true
	default:
		return false
	}
}

// State reports what Probe tells a remote caller of this worker: draining
// once asked to stop, idle once draining with nothing left in flight,
// waiting on upstream once claiming has stopped for an outage the gateway
// itself observed (mill#63), waiting on the claim command once that has
// said no, and claiming otherwise.
func (w *Worker) State() millv1.WorkerState {
	if !w.isDraining() {
		if w.Outage() != nil {
			return millv1.WorkerState_WORKER_STATE_WAITING_ON_UPSTREAM
		}
		if w.ClaimHold() != "" {
			return millv1.WorkerState_WORKER_STATE_WAITING_ON_CLAIM_COMMAND
		}
		return millv1.WorkerState_WORKER_STATE_CLAIMING
	}
	empty := true
	w.inFlight.Range(func(_, _ any) bool {
		empty = false
		return false
	})
	if empty {
		return millv1.WorkerState_WORKER_STATE_IDLE
	}
	return millv1.WorkerState_WORKER_STATE_DRAINING
}

// Outage is the upstream refusal this worker is currently waiting out, or
// nil while it is claiming normally — the fact Probe reports as
// [millv1.UpstreamOutage] once State is WAITING_ON_UPSTREAM.
func (w *Worker) Outage() *gateway.UpstreamRefusal {
	w.outageMu.Lock()
	defer w.outageMu.Unlock()
	return w.outage
}

// InFlight lists every node this worker is currently driving, for Probe.
func (w *Worker) InFlight() []RunningNode {
	var running []RunningNode
	w.inFlight.Range(func(_, v any) bool {
		running = append(running, v.(RunningNode))
		return true
	})
	return running
}

// printf writes one line of the worker's progress.
func (w *Worker) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(w.options.Out, format, args...)
}
