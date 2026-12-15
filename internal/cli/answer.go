package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/steading-ai/mill/internal/run"
)

// terminalAnswerer puts a gate's ask to the person running `mill run` and
// reads their answer from the terminal.
//
// This is the only place a gate is answered inside mill's own process, and
// it exists because `mill run` is a person watching one node go by: filing a
// gate and telling them to go and answer it elsewhere would be ceremony. The
// gate is still filed in skift first, and the answer is still written to
// skift as *their* act, not the mill's (docs/domain-model.md §Principal) —
// what this saves is the walk to another window, not the record.
//
// A worker never has one of these: `mill work` has nobody at its terminal,
// so it files the gate, releases the lease, and goes back to ClaimNext.
type terminalAnswerer struct {
	in  io.Reader
	out io.Writer
}

// hangupGrace is how long the end of the input waits to hear that the
// question was withdrawn.
const hangupGrace = time.Second

// Answer prints the ask and reads a yes or a no. Anything that is not an
// approval is a denial, including end of input: a gate nobody answered is
// not a gate that was approved. A question withdrawn while it waits is
// neither, and is ctx's error.
func (t *terminalAnswerer) Answer(ctx context.Context, ask run.Ask) (bool, error) {
	_, _ = fmt.Fprintf(t.out, "\n%s  %s\n\n%s\n\n", ask.GateRef, ask.Title, strings.TrimSpace(ask.Body))
	_, _ = fmt.Fprintf(t.out, "Approve %s? [y/N] ", ask.GateRef)
	// A read from a terminal cannot be interrupted, so it is left behind
	// when the question is withdrawn. The process is ending then.
	typed := make(chan string, 1)
	go func() {
		line, err := bufio.NewReader(t.in).ReadString('\n')
		if err != nil && line == "" {
			// A terminal that closes ends the input and sends a SIGHUP, in
			// no fixed order. Only the first without the second is an
			// answer.
			time.Sleep(hangupGrace)
		}
		typed <- line
	}()
	select {
	case line := <-typed:
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true, nil
		default:
			return false, nil
		}
	case <-ctx.Done():
		_, _ = fmt.Fprintln(t.out)
		return false, ctx.Err()
	}
}

var _ run.Answerer = (*terminalAnswerer)(nil)

// NewTerminalAnswerer is the person at a terminal, reading from in and
// writing to out. `mill run` builds one when it is not told to leave its
// gates for somebody elsewhere.
func NewTerminalAnswerer(in io.Reader, out io.Writer) run.Answerer {
	return &terminalAnswerer{in: in, out: out}
}
