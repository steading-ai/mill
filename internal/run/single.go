package run

import (
	"context"
	"errors"
	"sync"
)

// Single is `mill run`: one named node, driven once, and stopped the two
// ways a [Worker] is (docs/architecture.md §"Failure and stop"). What each
// stop writes is the run loop's, so the two commands leave the same run
// behind for the next claim.
type Single struct {
	runner   *Runner
	nodeRef  string
	draining chan struct{}
	once     sync.Once
}

// NewSingle is one drive of nodeRef by runner.
func NewSingle(runner *Runner, nodeRef string) *Single {
	return &Single{runner: runner, nodeRef: nodeRef, draining: make(chan struct{})}
}

// Drain asks the run to stop at its next step boundary. It returns at once;
// [Single.Run] is what reports that the run has stopped. Draining twice is
// not an error.
func (s *Single) Drain() {
	s.once.Do(func() {
		// Somebody may be watching a step that has an hour left to run.
		s.runner.options.Log.Info("stopping at the next step boundary; a second signal, or the grace window ending, kills the step",
			"node", s.nodeRef)
		close(s.draining)
	})
}

// Run drives the node until its run ends or stops.
//
// ctx is the kill, as it is [Worker.Run]'s: cancelling it ends the step in
// flight and returns [ErrKilled], unless the run had finished by then.
func (s *Single) Run(ctx context.Context) error {
	// A kill takes as long as the step's processes do to go, and silence would
	// invite the signal that gives up on it.
	defer context.AfterFunc(ctx, func() {
		s.runner.options.Log.Info("killing the step, then releasing the lease; another signal exits without the release",
			"node", s.nodeRef)
	})()
	err := s.runner.executeNode(ctx, s.nodeRef, s.draining)
	if ctx.Err() != nil && (errors.Is(err, errReleased) || cutOff(err)) {
		return ErrKilled
	}
	return settled(err)
}
