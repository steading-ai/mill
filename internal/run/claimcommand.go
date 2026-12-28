package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/steading-ai/mill/internal/workspace"
)

// The operator's say in whether the worker asks skift for work at all
// (docs/architecture.md §"Failure and stop"). The command answers with its
// exit status and never sees the backlog, so it cannot pick or order work
// (ADR-002).

const (
	// ClaimCommandTimeout bounds one run of the claim command.
	ClaimCommandTimeout = 30 * time.Second
	// DefaultClaimInterval is how long a worker told not to claim waits
	// before it asks again.
	DefaultClaimInterval = 30 * time.Second
	// claimExitNotNow is the exit status that says "not now": sysexits'
	// EX_TEMPFAIL.
	claimExitNotNow = 75
	// claimOutputLimit is how much of each of the command's streams is kept
	// to take the reason from.
	claimOutputLimit = 1 << 10
)

// ClaimCommand is the configured command a worker runs before each claim.
type ClaimCommand struct {
	// Path is the program to run.
	Path string
	// Args are its arguments.
	Args []string
	// Timeout bounds one run. Zero takes [ClaimCommandTimeout].
	Timeout time.Duration
}

// ParseClaimCommand reads a configured command, split on whitespace with no
// shell, the way `notify_command` is read. Empty is no command.
func ParseClaimCommand(command string) *ClaimCommand {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return nil
	}
	return &ClaimCommand{Path: fields[0], Args: fields[1:]}
}

// claimAnswer is what one run of the command said. The zero value is "go".
type claimAnswer struct {
	// held says not to claim.
	held bool
	// reason is the command's own, or what went wrong with it.
	reason string
	// failed says the command answered neither 0 nor 75.
	failed bool
}

// ask runs the command once. Cancelling ctx kills it and everything in its
// process group.
func (c *ClaimCommand) ask(ctx context.Context) claimAnswer {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = ClaimCommandTimeout
	}
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("no answer within %s", timeout))
	defer cancel()

	process, err := workspace.Spawner{}.Exec(ctx, workspace.Command{Path: c.Path, Args: c.Args})
	if err != nil {
		return claimFailed(err)
	}
	_ = process.Stdin.Close()

	done := make(chan claimAnswer, 1)
	go func() {
		// Both streams drain at once, so a command that fills one pipe is
		// not left blocked while the other is read.
		complaint := make(chan string, 1)
		go func() { complaint <- firstLineOf(process.Stderr) }()
		said, complained := firstLineOf(process.Stdout), <-complaint
		switch result := process.Wait(); result.Status {
		case 0:
			done <- claimAnswer{}
		case claimExitNotNow:
			if said == "" {
				said = "the claim command gave no reason"
			}
			done <- claimAnswer{held: true, reason: said}
		default:
			detail := fmt.Sprintf("exit %d", result.Status)
			if result.Signal != 0 {
				detail = fmt.Sprintf("killed by signal %d (%s)", result.Signal, syscall.Signal(result.Signal))
			}
			if complained != "" {
				detail += ": " + complained
			}
			done <- claimFailed(errors.New(detail))
		}
	}()

	select {
	case answer := <-done:
		return answer
	case <-ctx.Done():
		_ = process.Signal(syscall.SIGKILL)
		select {
		case <-done:
		case <-time.After(time.Second):
			// Something left the process group and still holds a pipe.
			// Closing this end stops the reads and releases them.
			_ = process.Stdout.Close()
			_ = process.Stderr.Close()
		}
		return claimFailed(context.Cause(ctx))
	}
}

// Probe runs the command once outside a worker, for `mill doctor`. holding is
// the reason it gave for "not now", empty when it said to claim. err says it
// answered neither.
func (c *ClaimCommand) Probe(ctx context.Context) (holding string, err error) {
	answer := c.ask(ctx)
	switch {
	case answer.failed:
		return "", errors.New(answer.reason)
	case answer.held:
		return answer.reason, nil
	}
	return "", nil
}

func claimFailed(err error) claimAnswer {
	return claimAnswer{held: true, failed: true, reason: "the claim command failed: " + err.Error()}
}

// firstLineOf reads a stream to its end and returns the first line of what
// was said, bounded by claimOutputLimit. The line goes to the worker's output,
// `mill status` and a proto string, so it comes back as valid UTF-8 with no
// control characters.
func firstLineOf(stream io.Reader) string {
	head, _ := io.ReadAll(io.LimitReader(stream, claimOutputLimit))
	_, _ = io.Copy(io.Discard, stream)
	line, _, _ := strings.Cut(strings.TrimSpace(string(head)), "\n")
	line = strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(line, string(utf8.RuneError)))
	return strings.TrimSpace(line)
}

// mayClaim asks the claim command, if there is one, and records the answer
// for [Worker.State], [Worker.ClaimHold] and the worker's output. A command
// cut short by a stop records nothing.
func (w *Worker) mayClaim(ctx context.Context) bool {
	command := w.options.ClaimCommand
	if command == nil {
		return true
	}
	answer := command.ask(ctx)
	if ctx.Err() != nil {
		return false
	}

	w.claimMu.Lock()
	previous := w.claimHold
	w.claimHold = answer
	w.claimMu.Unlock()

	// Said once per change rather than at every ask: a held worker asks
	// twice a minute, and a reason that counts minutes changes every time.
	switch {
	case answer.failed:
		if !previous.failed || previous.reason != answer.reason {
			w.options.Log.Error("not claiming", "command", command.Path, "reason", answer.reason)
			w.printf("not claiming: %s\n", answer.reason)
		}
	case answer.held:
		if !previous.held || previous.failed {
			w.printf("not claiming: %s\n", answer.reason)
		}
	case previous.held:
		w.printf("claiming again\n")
	}
	return !answer.held
}

// ClaimHold is why the claim command is keeping this worker from claiming,
// or empty while it is not.
func (w *Worker) ClaimHold() string {
	w.claimMu.Lock()
	defer w.claimMu.Unlock()
	return w.claimHold.reason
}
