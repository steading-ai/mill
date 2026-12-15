package local

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/steading-ai/mill/internal/workspace"
)

// DefaultGrace is how long a step's processes may take to stop cleanly once
// EndStep asks them to, before it escalates. It matches
// claude.DefaultGrace's value without importing it:
// internal/workspace/local sits below internal/harness/claude in the
// dependency graph, so the two are a sibling constant each, not one shared.
const DefaultGrace = 5 * time.Second

// killMode is how EndStep reaps what a step spawned.
type killMode int

const (
	// killModeGroup signals the process group [workspace.Spawner.Exec]
	// already puts every command in. It does not reach a grandchild that
	// detached into a session of its own (setsid, nohup … &).
	killModeGroup killMode = iota
	// killModeScope runs every command under a systemd --user scope of its
	// own, stopped by unit name. It is the only one of the two that reaches
	// a detached grandchild, because the scope is a cgroup and cgroup
	// membership does not depend on process ancestry.
	killModeScope
)

// stepState is what BeginStep opens and EndStep tears down: the scratch a
// step's commands run under, and everything the shared execer tracked
// against it so EndStep can reap it without the caller remembering
// anything.
type stepState struct {
	name    string // "mill-<runID>-<ordinal>", unique across the host
	attempt string // random, unique to this BeginStep; part of every scope's name
	dir     string // the step's directory under the run's, holding bin
	tmp     string // TMPDIR every command in the step gets
	bin     string // PATH-prepended directory holding the podman/docker shims

	mu        sync.Mutex
	processes []*workspace.Process // killModeGroup
	counter   int                  // killModeScope, per-attempt unit-name suffix
}

// grace is the workspace's configured grace window, or [DefaultGrace].
func (w *Workspace) grace() time.Duration {
	if w.options.Grace > 0 {
		return w.options.Grace
	}
	return DefaultGrace
}

// stepTmp is the TMPDIR a step's commands get: a directory of its own under
// the worker's temporary directory, named for the end of the run's id and
// the step's ordinal. It is not under the run's directory because a unix
// socket's path holds 107 bytes, and what a command builds beneath its
// TMPDIR (a test's own scratch, then a socket in it) has to fit: beneath
// the run's directory the TMPDIR alone was 63 bytes, and mill's own specs'
// sockets came to 116. The end of a ULID is its random part, so eight
// characters of it and the ordinal do not collide across the runs of one
// host.
func stepTmp(runID string, ordinal int) string {
	short := runID
	if len(short) > 8 {
		short = short[len(short)-8:]
	}
	return filepath.Join(os.TempDir(), "m"+short+"-"+strconv.Itoa(ordinal))
}

// BeginStep implements workspace.StepBoundary: it names the step, gives it
// a fresh scratch directory, and probes once per workspace whether this
// account can run a systemd --user scope.
//
// A worker that crashed mid-step and resumes starts its ordinal count over
// at 1, since local does not implement workspace.StepResumer, so BeginStep
// treats an already-used name as a crashed attempt's leftovers rather than
// refusing: it ends whatever that attempt left running, then removes its
// scratch. A step this workspace still has open is reaped as EndStep would.
// A crashed worker's step is known only to systemd, so in scope mode every
// scope under the step's name is stopped by pattern. Its scope names carry
// the attempt, so the new attempt's never collide with the old one's.
func (w *Workspace) BeginStep(ctx context.Context, ordinal int) error {
	handle := w.snapshot()
	if handle == nil {
		return ErrNotCreated
	}
	w.killOnce.Do(func() { w.killMode, w.scopeNoExpand = w.probeKillMode(ctx, handle.RunID) })

	name := stepName(handle.RunID, ordinal)
	w.stepMu.Lock()
	open := w.step
	w.step = nil
	mode := w.killMode
	w.stepMu.Unlock()
	if open != nil {
		if err := w.reap(ctx, open, mode); err != nil {
			return fmt.Errorf("workspace: begin step %d: %w", ordinal, err)
		}
	}
	if mode == killModeScope {
		if err := w.stopScopes(ctx, name+"-*.scope"); err != nil {
			return fmt.Errorf("workspace: begin step %d: %w", ordinal, err)
		}
	}
	attempt, err := newAttempt()
	if err != nil {
		return fmt.Errorf("workspace: begin step %d: %w", ordinal, err)
	}
	dir := filepath.Join(filepath.Dir(handle.Root), stepDirName, strconv.Itoa(ordinal))
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("workspace: begin step %d: %w", ordinal, err)
	}
	tmp := stepTmp(handle.RunID, ordinal)
	bin := filepath.Join(dir, "bin")
	if err := os.RemoveAll(tmp); err != nil {
		return fmt.Errorf("workspace: begin step %d: %w", ordinal, err)
	}
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return fmt.Errorf("workspace: begin step %d: %w", ordinal, err)
	}
	if err := writeContainerShims(bin, name); err != nil {
		return fmt.Errorf("workspace: begin step %d: %w", ordinal, err)
	}

	w.stepMu.Lock()
	w.step = &stepState{name: name, attempt: attempt, dir: dir, tmp: tmp, bin: bin}
	w.stepMu.Unlock()
	return nil
}

// EndStep implements workspace.StepBoundary: it reaps every process or
// scope the step's commands ran under, sweeps any container they labelled,
// and removes the step's scratch. Every one of those runs even when an
// earlier one fails, since a workspace that leaked half its cleanup because
// the other half errored is the exact failure mode this exists to close;
// the caller (internal/run/walk.go's underBoundary) only logs what EndStep
// returns; it does not fail the run on it.
func (w *Workspace) EndStep(ctx context.Context, _ int, _ bool) error {
	w.stepMu.Lock()
	step := w.step
	w.step = nil
	mode := w.killMode
	w.stepMu.Unlock()
	if step == nil {
		return nil
	}

	var errs []error
	if err := w.reap(ctx, step, mode); err != nil {
		errs = append(errs, err)
	}
	if err := w.sweepContainers(ctx, step.name); err != nil {
		errs = append(errs, err)
	}
	for _, scratch := range []string{step.tmp, step.dir} {
		if err := os.RemoveAll(scratch); err != nil {
			errs = append(errs, fmt.Errorf("workspace: end step: %w", err))
		}
	}
	return errors.Join(errs...)
}

// reap stops everything the step's commands were tracked under. In scope
// mode, `systemctl --user stop` is synchronous and systemd's own
// TimeoutStopSec (set when the scope was created) escalates to SIGKILL on
// its own, so this only has to ask and wait. It asks by the attempt's
// pattern, not by each unit's name: a scope whose command already exited
// was released by --collect, and a pattern matches only what is still
// loaded, where a name that is gone fails. In group mode there is no
// synchronous "stop and confirm dead": the tracked *workspace.Process is
// the direct child of Exec, and its Wait is owned by whoever called
// Exec — check.Run, the harness adapter's flight — so reaping here must
// never call Wait itself, or a second call on the same *exec.Cmd panics.
// Signal's own "already gone" case is silent success (workspace.Process.Signal),
// which also rules out polling for death; the grace window is a plain sleep
// instead, and SIGKILL is sent unconditionally after it, harmless if the
// group is already gone.
func (w *Workspace) reap(ctx context.Context, step *stepState, mode killMode) error {
	step.mu.Lock()
	processes := append([]*workspace.Process(nil), step.processes...)
	started := step.counter
	step.mu.Unlock()

	if mode == killModeScope {
		if started == 0 {
			return nil
		}
		return w.stopScopes(ctx, step.name+"-"+step.attempt+"-*.scope")
	}

	if len(processes) == 0 {
		return nil
	}
	for _, process := range processes {
		_ = process.Signal(syscall.SIGTERM)
	}
	select {
	case <-time.After(w.grace()):
	case <-ctx.Done():
	}
	for _, process := range processes {
		_ = process.Signal(syscall.SIGKILL)
	}
	return nil
}

// scopeNoExpandFlag keeps systemd-run from expanding $ in a scoped command's
// own command line. systemd 254 added the switch, and until 258 warns on
// every scope whose command line has a $ and does not carry it; 258 made
// expanding the default for --scope (systemd's NEWS, 254 and 258). Expanding
// replaces a ${VAR} anywhere in an argument, from systemd-run's environment
// and with nothing when it is unset there, so
// `sh -c 'for f in a b; do echo "${f}"; done'` would echo two empty lines.
// A systemd older than 254 refuses the switch, and does not expand either,
// so for it the flag is simply left off.
const scopeNoExpandFlag = "--expand-environment=no"

// probeKillMode reports whether this account's session can run a systemd
// --user scope, by actually running one: `systemd-run --user --scope` needs
// a real user session (logind, an active D-Bus connection) that a bare
// account on a host with no login manager may not have, and the only
// reliable way to find out is to ask for the exact shape EndStep will later
// stop. It asks with the bus variables every scoped command's systemd-run
// is given (wrapScope), so what the probe finds is what a step gets.
//
// It asks with scopeNoExpandFlag, as steps will, and again without it only
// when systemd-run refused that very switch; noExpand is whether steps
// carry it. Any other failure means no scope here: the workspace falls back
// to process groups, and says so, because a detached daemon then outlives
// its step.
func (w *Workspace) probeKillMode(ctx context.Context, runID string) (mode killMode, noExpand bool) {
	attempt, err := newAttempt()
	if err == nil {
		scope := []string{"--user", "--scope", "--collect", "--unit=mill-probe-" + strconv.Itoa(os.Getpid()) + "-" + attempt}
		noExpand = true
		_, err = w.runUserTool(ctx, "systemd-run", slices.Concat(scope, []string{scopeNoExpandFlag, "--", "true"})...)
		if refusedSwitch(err, scopeNoExpandFlag) {
			noExpand = false
			_, err = w.runUserTool(ctx, "systemd-run", slices.Concat(scope, []string{"--", "true"})...)
		}
	}
	if err != nil {
		w.notice("run %s: no systemd --user scope, so its steps are reaped by process group, and a process that detaches into a session of its own outlives its step: %v", runID, err)
		return killModeGroup, false
	}
	return killModeScope, noExpand
}

// refusedSwitch reports whether err is a systemd tool that exited because
// it does not know the switch. systemd tools exit 1 for nearly everything,
// so only the message tells: it is getopt_long's, printed before the tool
// looks for a bus, and in English under any locale because systemd-run does
// not set one.
func refusedSwitch(err error, flag string) bool {
	var exit *toolExit
	return errors.As(err, &exit) && strings.Contains(exit.stderr, "unrecognized option '"+flag+"'")
}

// notice writes one of the workspace's own lines to [Options.Notices].
func (w *Workspace) notice(format string, args ...any) {
	if w.options.Notices != nil {
		_, _ = fmt.Fprintln(w.options.Notices, w.redactor.String("workspace: "+fmt.Sprintf(format, args...)))
	}
}

// unitNotLoaded is systemctl's exit status for a unit that is not loaded
// (systemctl(1) §"Exit status", 5: "program is not installed"), which is
// how it reports stopping a unit that --collect has already released.
const unitNotLoaded = 5

// stopScopes stops every loaded scope pattern matches and waits for them
// to stop. A pattern matches only loaded units, but a scope whose command
// exits between the match and the stop is released by --collect, and the
// stop then reports it not loaded: it has already stopped, which is what
// was asked.
func (w *Workspace) stopScopes(ctx context.Context, pattern string) error {
	_, err := w.runUserTool(ctx, "systemctl", "--user", "stop", pattern)
	var exit *toolExit
	if errors.As(err, &exit) && exit.status == unitNotLoaded {
		return nil
	}
	return err
}

// toolExit is a management command that ran and exited non-zero.
type toolExit struct {
	command string
	status  int
	stderr  string
}

func (e *toolExit) Error() string {
	return fmt.Sprintf("workspace: %s exited %d: %s", e.command, e.status, e.stderr)
}

// userBus is how systemd's user-session tools find the account's bus: the
// mill's own DBUS_SESSION_BUS_ADDRESS and XDG_RUNTIME_DIR, whichever are
// set. Neither is on the floor's way into a step unchanged:
// DBUS_SESSION_BUS_ADDRESS is not on [workspace.FloorNames] at all, and a
// caller with ClearEnv drops XDG_RUNTIME_DIR. So systemd-run and systemctl
// are given them here, and a scoped command has them removed again before
// it starts (wrapScope).
func userBus() map[string]string {
	bus := map[string]string{}
	for _, name := range []string{"DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR"} {
		if value, ok := os.LookupEnv(name); ok {
			bus[name] = value
		}
	}
	return bus
}

// newAttempt is eight random hex characters: unique enough that two
// attempts at one step, or two specs' workspaces with the same run id,
// never name a scope alike.
func newAttempt() (string, error) {
	raw := make([]byte, 4)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// attemptExecer is the one execer every process a step spawns runs
// through, whichever of Workspace.Exec (a check, a preparatory step) or
// Workspace.SessionExec (a skill step's session, and everything it spawns
// beneath it) reached it: it merges the step's TMPDIR and PATH-shim
// directory into whatever Command.Env the caller already built — added,
// never replacing, so it composes with the harness adapter's own
// ClearEnv-true environment the same way it composes with Exec's
// WORKSPACE_SOCKET/STEP_TOKEN — wraps the command in a systemd --user scope
// when the workspace's probe found one usable, and records what it started
// against the current step so EndStep can reap it. A command run with no
// step open — before the first BeginStep, or a verb's own git call, which
// runs directly through w.execer and never through here — passes straight
// through.
type attemptExecer struct {
	w *Workspace
}

func (a attemptExecer) Exec(ctx context.Context, command workspace.Command) (*workspace.Process, error) {
	a.w.stepMu.Lock()
	step := a.w.step
	mode := a.w.killMode
	a.w.stepMu.Unlock()
	if step == nil {
		return a.w.execer.Exec(ctx, command)
	}

	env := maps.Clone(command.Env)
	if env == nil {
		env = map[string]string{}
	}
	env["TMPDIR"] = step.tmp
	path, ok := env["PATH"]
	if !ok {
		// Command carries no PATH of its own: it will inherit the floor's,
		// which for this workspace's own execer is built from the mill's
		// environment (New's workspace.Floor(os.Environ())) — the same
		// source read here, so the shim directory lands ahead of the PATH
		// the child would otherwise get either way.
		path = os.Getenv("PATH")
	}
	env["PATH"] = step.bin + string(os.PathListSeparator) + path
	command.Env = env

	if mode != killModeScope {
		process, err := a.w.execer.Exec(ctx, command)
		if err != nil {
			return nil, err
		}
		step.mu.Lock()
		step.processes = append(step.processes, process)
		step.mu.Unlock()
		return process, nil
	}

	step.mu.Lock()
	step.counter++
	unit := step.name + "-" + step.attempt + "-" + strconv.Itoa(step.counter) + ".scope"
	step.mu.Unlock()
	return a.w.execer.Exec(ctx, wrapScope(command, unit, a.w.grace(), userBus(), a.w.scopeNoExpand))
}

// wrapScope rewrites command to run under a systemd --user scope of its
// own: `--collect` releases the unit as soon as it stops, so a step that
// runs many commands does not accumulate stopped units for
// `systemctl --user list-units` to keep showing, and TimeoutStopSec is set
// from grace so `systemctl --user stop` escalates to SIGKILL on the same
// schedule group mode uses, without EndStep managing the escalation itself.
//
// A scope's command runs in systemd-run's own process, with its
// environment, and systemd-run needs the account's bus to create the
// scope. So the bus variables the command does not already carry are added
// for systemd-run and removed by env(1) before the command starts: the
// command sees exactly the environment its caller built.
//
// With noExpand, systemd-run is told not to expand $ in the command's own
// arguments ([scopeNoExpandFlag]).
func wrapScope(command workspace.Command, unit string, grace time.Duration, bus map[string]string, noExpand bool) workspace.Command {
	env := maps.Clone(command.Env)
	if env == nil {
		env = map[string]string{}
	}
	var added []string
	for _, name := range slices.Sorted(maps.Keys(bus)) {
		if _, own := env[name]; own {
			continue
		}
		if !command.ClearEnv && workspace.OnFloor(name) {
			// The floor carries it to the command anyway.
			continue
		}
		env[name] = bus[name]
		added = append(added, name)
	}

	args := make([]string, 0, len(command.Args)+8+2*len(added))
	args = append(args,
		"--user", "--scope", "--unit="+unit, "--collect",
		"--property=TimeoutStopSec="+grace.String())
	if noExpand {
		args = append(args, scopeNoExpandFlag)
	}
	args = append(args, "--")
	if len(added) > 0 {
		args = append(args, "env")
		for _, name := range added {
			args = append(args, "-u", name)
		}
		args = append(args, "--")
	}
	args = append(args, command.Path)
	args = append(args, command.Args...)
	command.Path = "systemd-run"
	command.Args = args
	command.Env = env
	return command
}

// runTool runs one of the workspace's own management commands — probing,
// stopping a scope, sweeping a container — through w.execer directly, never
// through attemptExecer: these are the workspace's own bookkeeping, not a
// step's process, and running them through the decorator would try to
// track a `systemctl stop` invocation against the very step it is ending.
func (w *Workspace) runTool(ctx context.Context, path string, args ...string) (string, error) {
	return w.runToolEnv(ctx, nil, path, args...)
}

// runUserTool is runTool for systemd's user-session tools, which need the
// account's bus ([userBus]).
func (w *Workspace) runUserTool(ctx context.Context, path string, args ...string) (string, error) {
	return w.runToolEnv(ctx, userBus(), path, args...)
}

func (w *Workspace) runToolEnv(ctx context.Context, env map[string]string, path string, args ...string) (string, error) {
	process, err := w.execer.Exec(ctx, workspace.Command{Path: path, Args: args, Env: env})
	if err != nil {
		return "", fmt.Errorf("workspace: %s %s: %w", path, strings.Join(args, " "), err)
	}
	_ = process.Stdin.Close()
	stdoutCh := make(chan string, 1)
	go func() {
		out, _ := io.ReadAll(process.Stdout)
		stdoutCh <- string(out)
	}()
	errOut, _ := io.ReadAll(process.Stderr)
	stdout := <-stdoutCh
	result := process.Wait()
	if result.Status != 0 {
		return stdout, &toolExit{
			command: path + " " + strings.Join(args, " "),
			status:  int(result.Status),
			stderr:  strings.TrimSpace(string(errOut)),
		}
	}
	return stdout, nil
}

// stepName is the identity a step's scope units and container labels carry:
// unique across the host because it combines the workspace's own run id
// with the step's ordinal, without needing the store's StepRun id —
// workspace.StepBoundary's contract only ever hands BeginStep/EndStep the
// ordinal.
func stepName(runID string, ordinal int) string {
	return "mill-" + runID + "-" + strconv.Itoa(ordinal)
}
