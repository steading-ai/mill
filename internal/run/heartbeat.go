package run

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/skift"
)

// heartbeat holds the lease for the whole run, in a goroutine independent of
// any step.
//
// docs/architecture.md §Heartbeat: skift's TTL is fifteen minutes and a
// single implement step can run an hour, so the worker — not the session —
// renews, for as long as any step runs. A renewal refused is the signal to
// stop: the step's context is cancelled, the run is abandoned locally, and
// nothing further is written on either side. A renewal that never got an
// answer is not a refusal: it is tried again while the lease has time left
// by [Runner.leaseLeft], and stops the run like a refusal once it does not.
//
// The same tick reads `cancel_requested` off the run, which is the only
// polling the design allows and the only place a cancellation is noticed.
//
// Stopping is not the heartbeat's concern: a graceful stop is decided by
// walk() at the next step boundary, not by cancelling a step in flight. Only
// a kill — a second signal, or the grace window elapsing, which cancels ctx,
// the step context's parent — reaches the heartbeat, through stepCtx.Done()
// below.
type heartbeat struct {
	// ctx is the context every step runs under. Cancelling it is how a
	// fenced or cancelled run stops what is in flight.
	ctx context.Context

	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once

	mu     sync.Mutex
	reason error
}

// heartbeatTimeout bounds one attempt at a renewal, and is the longest wait
// before a failed one is tried again.
const heartbeatTimeout = 10 * time.Second

// hold is what this host knows of how long its lease lasts.
type hold struct {
	// asked is when the request that last took or renewed the lease was sent.
	asked time.Time
	// expires is the expiry skift answered with, by skift's clock.
	expires time.Time
}

// holdOf is the hold a claim starts with.
func holdOf(claimed *skift.Claimed) hold {
	return hold{asked: claimed.Asked, expires: claimed.Lease.GetExpiresAt().AsTime()}
}

// age is how long ago the lease was last asked for. Go's monotonic clock can
// stop while the host sleeps and the wall clock can be stepped back, so the
// longer of the two readings is the one to believe.
func (h hold) age(now time.Time) time.Duration {
	return max(now.Sub(h.asked), now.Round(0).Sub(h.asked.Round(0)))
}

// startHeartbeat renews the lease until the returned heartbeat is stopped.
func (r *Runner) startHeartbeat(ctx context.Context, s *state) *heartbeat {
	stepCtx, cancel := context.WithCancel(ctx)
	h := &heartbeat{ctx: stepCtx, cancel: cancel, done: make(chan struct{})}

	go func() {
		defer close(h.done)
		// Ticking faster than the interval is what retries a failed renewal,
		// and what notices that the host slept through one.
		every := r.retryEvery()
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-stepCtx.Done():
				// stop() cancels stepCtx alone and leaves h.err() nil. A
				// cancelled parent is a kill — a second signal or the grace
				// window elapsing — and resolves to errShutdown, whether or
				// not stop() has since been called too.
				if ctx.Err() != nil {
					h.fail(errShutdown)
				}
				return
			case <-ticker.C:
				// Half a tick of slack, so a renewal due on this tick is not
				// put off to the next by the time the last one took to send.
				if s.held.age(r.options.Now()) < r.options.Interval-every/2 {
					continue
				}
				if err := r.beat(stepCtx, s); err != nil {
					h.fail(killed(ctx, err))
					return
				}
			}
		}
	}()
	return h
}

// killed is a renewal's failure as the heartbeat reports it: a call cut off
// by a kill is the kill, errShutdown, rather than the cancellation it
// returned. A fence the renewal saw first stays a fence.
func killed(ctx context.Context, err error) error {
	if ctx.Err() != nil && cutOff(err) && !isFenced(err) {
		return errShutdown
	}
	return err
}

// retryEvery is how often the heartbeat looks at the lease.
func (r *Runner) retryEvery() time.Duration {
	return min(r.options.Interval, heartbeatTimeout)
}

// leaseLeft is how long the run may go on without another renewal. It ends
// ahead of the lease by what a cancelled step may take to stop, so the step
// is gone before skift can hand the node to another worker.
//
// The TTL is counted from when the renewal was sent, which needs no
// agreement between this host's clock and skift's. Skift's own expiry only
// ever shortens it, for a server that granted less than it was asked for.
func (r *Runner) leaseLeft(s *state) time.Duration {
	now := r.options.Now()
	left := min(r.options.TTL-s.held.age(now), s.held.expires.Sub(now))
	return left - min(r.options.Grace+heartbeatTimeout, r.options.TTL/3)
}

// unanswered reports whether a renewal failed without skift deciding
// anything about the lease: it could not be reached, did not answer in time,
// or broke while answering. Every other code is an answer.
func unanswered(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeCanceled,
		connect.CodeAborted, connect.CodeInternal, connect.CodeUnknown:
		return true
	default:
		return false
	}
}

// beat is one heartbeat: renew the lease, then read the cancel flag.
func (r *Runner) beat(stepCtx context.Context, s *state) error {
	timeout := min(heartbeatTimeout, r.options.TTL/3)
	if left := r.leaseLeft(s); left > 0 {
		timeout = min(timeout, left)
	}
	ctx, cancel := context.WithTimeout(stepCtx, timeout)
	defer cancel()

	asked := r.options.Now()
	lease, renewErr := r.options.Skift.Heartbeat(ctx, s.leaseID(), r.options.TTL)
	switch {
	case renewErr == nil:
		s.held = hold{asked: asked, expires: lease.GetExpiresAt().AsTime()}
	case isFenced(renewErr):
		// A fenced renewal does not necessarily mean this run lost the
		// race for the node: try to win it back before giving up.
		if reclaimErr := r.reclaim(stepCtx, s); reclaimErr != nil {
			return errors.Join(errReclaimFailed, ErrFenced, reclaimErr)
		}
		renewErr = nil
	case stepCtx.Err() != nil || !unanswered(renewErr):
		return renewErr
	}

	cancelled := r.cancelRequested(ctx, s)
	switch left := r.leaseLeft(s); {
	case cancelled:
		return errCancelled
	case renewErr == nil:
		return nil
	case left <= r.retryEvery():
		// The next try would come too late to stop the step in time.
		return renewErr
	default:
		r.options.Log.Warn("renewing the lease; trying again while it lasts",
			"run", s.run.GetId(), "left", left, "error", renewErr)
		return nil
	}
}

// cancelRequested reads the run's cancel flag.
func (r *Runner) cancelRequested(ctx context.Context, s *state) bool {
	run, _, err := r.runByNode(ctx, s.node.GetId())
	if err != nil {
		// A store that cannot be read is not a reason to drop a lease that
		// is still live. The next heartbeat asks again.
		r.options.Log.Warn("reading the run at a heartbeat", "error", err)
		return false
	}
	return run.GetCancelRequested()
}

// errReclaimFailed marks a fenced heartbeat whose reclaim did not win the
// node back, so walk.go's stopped() can tell it apart from a plain fence and
// write the run `stopped` instead of leaving it `running` with a dead lease.
// It is joined together with ErrFenced, not used to replace it: every other
// caller that checks for a fence still needs to match.
var errReclaimFailed = errors.New("run: reclaim failed")

// reclaim tries to win the run's own node back after its lease expired, so a
// step already in flight can keep running under a fresh lease instead of
// being fenced. It succeeds only when nobody else holds the node: a claim
// refused because another holder has it is left to the caller to fence on,
// exactly as an unreclaimed fenced heartbeat does today. It is bounded,
// because the step is running without a lease until it answers.
func (r *Runner) reclaim(ctx context.Context, s *state) error {
	ctx, cancel := context.WithTimeout(ctx, heartbeatTimeout)
	defer cancel()
	claimed, err := s.skift.Claim(ctx, s.node.GetReference())
	if err != nil {
		r.options.Log.Warn("reclaiming a fenced node: claim refused",
			"node", s.node.GetReference(), "run", s.run.GetId(), "error", err)
		return err
	}
	if _, err := call(ctx, r.options.Store.SetLease, &millv1.SetLeaseRequest{
		LeaseId:   claimed.Lease.GetId(),
		RunId:     s.run.GetId(),
		WorkerRef: r.options.WorkerRef,
	}); err != nil {
		r.options.Log.Warn("reclaiming a fenced node: setting the new lease failed",
			"node", s.node.GetReference(), "run", s.run.GetId(), "error", err)
		return err
	}
	s.setLease(claimed.Lease.GetId())
	s.held = holdOf(claimed)
	r.options.Log.Debug("reclaimed a fenced node",
		"node", s.node.GetReference(), "run", s.run.GetId(), "lease", claimed.Lease.GetId())
	return nil
}

// reclaimFailedStep writes what an unreclaimed fence means: the attempt this
// worker had open is aborted and the run's lease is given back, both under
// the old lease s.leaseID() still holds, so the next claim — by another
// worker, or this one once it notices the node is open again — resumes it
// rather than finding it stuck `running` behind a lease skift has already
// moved on from.
//
// Both writes present the stale lease as their fencing token, so a race
// where another worker's SetLease already won is tolerated rather than
// treated as a failure: the store's own compare-and-swap refuses the write
// with a fenced error, which is exactly the outcome wanted — that worker's
// row is left untouched (Invariant 9).
func (r *Runner) reclaimFailedStep(ctx context.Context, s *state) error {
	ctx, cancel := stopping(ctx)
	defer cancel()
	tolerateFenced := func(err error) error {
		if err != nil && !isFenced(err) {
			return err
		}
		return nil
	}
	_, err := call(ctx, r.options.Store.AbortOpenStepRuns, &millv1.AbortOpenStepRunsRequest{
		LeaseId: s.leaseID(),
		RunId:   s.run.GetId(),
		Reason:  "fenced",
	})
	if err := tolerateFenced(err); err != nil {
		return err
	}
	_, err = call(ctx, r.options.Store.ReleaseLease, &millv1.ReleaseLeaseRequest{
		LeaseId: s.leaseID(),
		RunId:   s.run.GetId(),
	})
	return tolerateFenced(err)
}

// fail records why the heartbeat stopped and cancels the step.
func (h *heartbeat) fail(err error) {
	h.mu.Lock()
	if h.reason == nil {
		h.reason = err
	}
	h.mu.Unlock()
	h.cancel()
}

// stop ends the heartbeat and waits for its goroutine.
func (h *heartbeat) stop() {
	h.once.Do(func() {
		h.cancel()
		<-h.done
	})
}

// err is why the heartbeat stopped, or nil when it was simply stopped.
func (h *heartbeat) err() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reason
}

// containsAny reports whether text holds any of the marks, case-insensitively.
func containsAny(text string, marks ...string) bool {
	lower := strings.ToLower(text)
	for _, mark := range marks {
		if strings.Contains(lower, mark) {
			return true
		}
	}
	return false
}
