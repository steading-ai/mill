package run

import (
	"bytes"
	"context"
	"encoding/json"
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
// (docs/architecture.md §"Failure and stop"). The command reads JSON, answers
// with its exit status and optionally JSON, and never sees the backlog, so it
// cannot pick or order work (ADR-002). docs/tools.md §Configuration is the
// contract operators' scripts are written against: it grows by adding, never
// by changing what a field or a status already means.

const (
	// ClaimCommandTimeout bounds one run of the claim command.
	ClaimCommandTimeout = 30 * time.Second
	// DefaultClaimInterval is how long a worker told not to claim waits
	// before it asks again.
	DefaultClaimInterval = 30 * time.Second
	// claimExitNotNow is the exit status that says "not now": sysexits'
	// EX_TEMPFAIL.
	claimExitNotNow = 75
	// claimAnswerLimit is how much of the command's standard output is read
	// as its answer. A JSON answer longer than this is refused.
	claimAnswerLimit = 8 << 10
	// claimReasonLimit bounds a reason, and how much of standard error is
	// kept to take one from.
	claimReasonLimit = 1 << 10
)

// claimEvent says what the worker is about to do.
type claimEvent string

const (
	// claimNew is asked before claiming new work.
	claimNew claimEvent = "claim"
	// claimResume is asked before a restarted worker picks its own run up.
	claimResume claimEvent = "resume"
)

// claimInput is what the command reads on standard input
// (docs/schemas/claim-command-input.schema.json). It names no node and no
// run (ADR-002).
type claimInput struct {
	Event    claimEvent `json:"event"`
	Projects []string   `json:"projects"`
	Labels   []string   `json:"labels"`
	Running  int        `json:"running"`
}

// newClaimInput renders an unset filter as an empty array, never null.
func newClaimInput(event claimEvent, projects, labels []string, running int) claimInput {
	return claimInput{
		Event:    event,
		Projects: append([]string{}, projects...),
		Labels:   append([]string{}, labels...),
		Running:  running,
	}
}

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
	// failed says the command gave no answer mill can use.
	failed bool
}

// ask runs the command once with input on its standard input. Cancelling ctx
// kills it and everything in its process group.
func (c *ClaimCommand) ask(ctx context.Context, input claimInput) claimAnswer {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = ClaimCommandTimeout
	}
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, fmt.Errorf("no answer within %s", timeout))
	defer cancel()

	payload, err := json.Marshal(input)
	if err != nil {
		return claimFailed(err)
	}
	process, err := workspace.Spawner{}.Exec(ctx, workspace.Command{Path: c.Path, Args: c.Args})
	if err != nil {
		return claimFailed(err)
	}
	// Written aside, because the command need not read: the write then fails
	// once it exits, which is no fault of its own.
	go func() {
		_, _ = process.Stdin.Write(append(payload, '\n'))
		_ = process.Stdin.Close()
	}()

	done := make(chan claimAnswer, 1)
	go func() {
		// Both streams drain at once, so a command that fills one pipe is
		// not left blocked while the other is read.
		complaint := make(chan []byte, 1)
		go func() {
			head, _ := headOf(process.Stderr, claimReasonLimit)
			complaint <- head
		}()
		said, cut := headOf(process.Stdout, claimAnswerLimit)
		complained := reasonOf(string(<-complaint))
		switch result := process.Wait(); result.Status {
		case 0, claimExitNotNow:
			done <- claimAnswerFrom(result.Status, said, cut)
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
			// Closing this end stops the reads and writes and releases them.
			_ = process.Stdin.Close()
			_ = process.Stdout.Close()
			_ = process.Stderr.Close()
		}
		return claimFailed(context.Cause(ctx))
	}
}

// Probe runs the command once outside a worker, for `mill doctor`. holding is
// the reason it gave for "not now", empty when it said to claim. err says it
// gave no answer mill can use. It has no worker's filters to send.
func (c *ClaimCommand) Probe(ctx context.Context) (holding string, err error) {
	answer := c.ask(ctx, newClaimInput(claimNew, nil, nil, 0))
	switch {
	case answer.failed:
		return "", errors.New(answer.reason)
	case answer.held:
		return answer.reason, nil
	}
	return "", nil
}

// claimAnswerFrom reads the answer of a command that exited 0 or 75. cut
// says standard output was longer than what was kept of it.
func claimAnswerFrom(status int32, stdout []byte, cut bool) claimAnswer {
	text := bytes.TrimSpace(stdout)
	object := bytes.HasPrefix(text, []byte("{"))

	if status == claimExitNotNow {
		if object && !cut {
			if _, reason, err := parseClaimOutput(text); err == nil {
				return claimHeld(reason)
			}
		}
		return claimHeld(string(stdout))
	}

	// What was cut off a blank head could have been an object too.
	if cut && (object || len(text) == 0) {
		return claimFailed(fmt.Errorf("exit 0 with an answer longer than %d bytes", claimAnswerLimit))
	}
	if !object {
		// A log line ahead of the answer would otherwise turn "wait" into
		// a claim.
		if bytes.Contains(text, []byte("\n{")) {
			return claimFailed(errors.New("exit 0 with text before the JSON answer"))
		}
		return claimAnswer{}
	}
	wait, reason, err := parseClaimOutput(text)
	switch {
	case err != nil:
		return claimFailed(fmt.Errorf("exit 0: %w", err))
	case wait:
		return claimHeld(reason)
	}
	return claimAnswer{}
}

// parseClaimOutput reads a JSON answer
// (docs/schemas/claim-command-output.schema.json). Keys are matched exactly,
// so a misspelt "decision" is a missing one rather than a claim.
func parseClaimOutput(text []byte) (wait bool, reason string, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(text, &fields); err != nil {
		return false, "", fmt.Errorf("the answer is not valid JSON: %w", err)
	}
	raw, ok := fields["decision"]
	if !ok {
		return false, "", errors.New(`the answer has no "decision"`)
	}
	var decision string
	if err := json.Unmarshal(raw, &decision); err != nil || (decision != "claim" && decision != "wait") {
		return false, "", fmt.Errorf(`"decision" is %s, not "claim" or "wait"`, raw)
	}
	if raw, ok := fields["reason"]; ok {
		if err := json.Unmarshal(raw, &reason); err != nil {
			return false, "", errors.New(`"reason" is not a string`)
		}
	}
	return decision == "wait", reason, nil
}

// claimHeld is "not now", for the reason given.
func claimHeld(said string) claimAnswer {
	reason := reasonOf(said)
	if reason == "" {
		reason = "the claim command gave no reason"
	}
	return claimAnswer{held: true, reason: reason}
}

func claimFailed(err error) claimAnswer {
	return claimAnswer{held: true, failed: true, reason: reasonOf("the claim command failed: " + err.Error())}
}

// headOf reads a stream to its end, keeps its first limit bytes, and says
// whether there were more.
func headOf(stream io.Reader, limit int) (head []byte, cut bool) {
	head, _ = io.ReadAll(io.LimitReader(stream, int64(limit)+1))
	_, _ = io.Copy(io.Discard, stream)
	if len(head) > limit {
		return head[:limit], true
	}
	return head, false
}

// reasonOf is the first line of what was said, taken from its first
// claimReasonLimit bytes. The line goes to the worker's output, `mill status`
// and a proto string, so it comes back as valid UTF-8 with no control
// characters.
func reasonOf(said string) string {
	said = said[:min(len(said), claimReasonLimit)]
	line, _, _ := strings.Cut(strings.TrimSpace(said), "\n")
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
func (w *Worker) mayClaim(ctx context.Context, event claimEvent) bool {
	command := w.options.ClaimCommand
	if command == nil {
		return true
	}
	answer := command.ask(ctx, newClaimInput(event, w.options.Projects, w.options.Labels, len(w.InFlight())))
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
