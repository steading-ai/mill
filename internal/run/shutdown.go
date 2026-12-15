package run

import (
	"context"
	"errors"
	"time"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
)

// Stopping a worker, from the run's side.
//
// docs/architecture.md §"Failure and stop": on SIGTERM the worker stops
// claiming, lets the current step reach a boundary if it can inside the
// grace window, posts unposted usage, releases every lease with reason
// `preempted` and detail `shutdown` — skift's ReleaseReason has no shutdown
// value, and an operator taking the lease away is what preempted means —
// and leaves workspaces intact.
//
// That is a cancellation in every respect but who asked for it and what the
// event log records, so it is the same mechanism: the heartbeat raises
// [errShutdown], the step's context is cancelled, the adapter stops the
// session, and [Runner.shutdownStep] writes the facts that make the run
// resumable. "Resume is the crash path" is the whole of the recovery: the
// next claim finds a `stopped` run with an aborted attempt and starts the
// next attempt at the same step, in the same session.

// errShutdown is the process going away. The step is aborted, the lease
// released with preempted and detail `shutdown`, and the run stays resumable
// at that step.
var errShutdown = errors.New("run: shutting down")

// stopWrites bounds the writes a stop makes to one of skift or the ledger. A
// service that has stopped answering must not keep a process from stopping.
const stopWrites = 10 * time.Second

// stopping is the context of the writes a stop exists to make: ctx's end
// does not cut them off, and they do not wait forever.
func stopping(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), stopWrites)
}

// outliving is the context of a write whose answer has to be heard even when
// ctx ends while it is in flight: it ends as long after ctx as a stop's own
// writes are given, and never before.
func outliving(ctx context.Context) (context.Context, context.CancelFunc) {
	lasting, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(stopWrites, cancel) })
	return lasting, func() { stop(); cancel() }
}

// shutdownStep leaves the run where the next worker can pick it up.
//
// ctx may have ended: these writes are the point of the shutdown and must
// land.
func (r *Runner) shutdownStep(ctx context.Context, s *state) error {
	ctx, cancel := stopping(ctx)
	defer cancel()
	if _, err := call(ctx, r.options.Store.AbortOpenStepRuns, &millv1.AbortOpenStepRunsRequest{
		LeaseId: s.leaseID(),
		RunId:   s.run.GetId(),
		Reason:  "shutdown",
	}); err != nil {
		return err
	}
	if _, err := call(ctx, r.options.Store.ReleaseLease, &millv1.ReleaseLeaseRequest{
		LeaseId: s.leaseID(),
		RunId:   s.run.GetId(),
	}); err != nil {
		return err
	}
	if err := r.options.Skift.Release(ctx, s.leaseID(),
		skiftv1.ReleaseReason_RELEASE_REASON_PREEMPTED, "shutdown"); err != nil {
		return err
	}
	r.printf("shutting down; run %s stays resumable\n", s.run.GetId())
	return errReleased
}

// drainStep gives the run's lease back at a step boundary, deliberately not
// calling [Runner.shutdownStep]: nothing is open, so there is nothing for
// AbortOpenStepRuns to abort. Like shutdownStep, it ends the loop by
// returning errReleased: the run is left `stopped` with no lease
// (docs/ledger.md §Resume), and nothing downstream needs to tell a drain's
// release apart from any other. A kill that lands here finds the run already
// stopping, so it does not cut the two writes apart.
func (r *Runner) drainStep(ctx context.Context, s *state) error {
	ctx, cancel := stopping(ctx)
	defer cancel()
	if _, err := call(ctx, r.options.Store.ReleaseLease, &millv1.ReleaseLeaseRequest{
		LeaseId: s.leaseID(),
		RunId:   s.run.GetId(),
	}); err != nil {
		return err
	}
	if err := r.options.Skift.Release(ctx, s.leaseID(),
		skiftv1.ReleaseReason_RELEASE_REASON_PREEMPTED, "drain"); err != nil {
		return err
	}
	r.printf("draining; run %s stays resumable\n", s.run.GetId())
	return errReleased
}
