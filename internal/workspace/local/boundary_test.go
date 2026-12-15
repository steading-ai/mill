package local_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/mill/internal/workspace"
	"github.com/steading-ai/mill/internal/workspace/local"
)

// capture runs path through execer and returns its trimmed stdout, failing
// the spec if it exits non-zero.
func capture(execer workspace.Execer, command workspace.Command) string {
	GinkgoHelper()
	process, err := execer.Exec(context.Background(), command)
	Expect(err).NotTo(HaveOccurred())
	_ = process.Stdin.Close()
	out, err := io.ReadAll(process.Stdout)
	Expect(err).NotTo(HaveOccurred())
	errOut, err := io.ReadAll(process.Stderr)
	Expect(err).NotTo(HaveOccurred())
	result := process.Wait()
	Expect(result.Status).To(BeZero(), "stderr: %s", errOut)
	return strings.TrimSpace(string(out))
}

// requireUserScope skips the spec unless this account can run a systemd
// --user scope with the bus variables the workspace's own probe uses, which
// is when a workspace chooses scope mode.
func requireUserScope(ctx context.Context) {
	GinkgoHelper()
	env := map[string]string{}
	for _, name := range []string{"DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR"} {
		if value, ok := os.LookupEnv(name); ok {
			env[name] = value
		}
	}
	probe := workspace.Spawner{Floor: workspace.Floor(os.Environ())}
	proc, err := probe.Exec(ctx, workspace.Command{Path: "systemd-run", Env: env,
		Args: []string{"--user", "--scope", "--collect", "--unit=mill-spec-probe-" + strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36), "--", "true"}})
	if err != nil {
		Skip("systemd-run: " + err.Error())
	}
	_ = proc.Stdin.Close()
	_, _ = io.Copy(io.Discard, proc.Stdout)
	_, _ = io.Copy(io.Discard, proc.Stderr)
	if proc.Wait().Status != 0 {
		Skip("no usable systemd --user session in this spec environment")
	}
}

// startUntilStopped starts a command through execer that announces itself
// and then runs until something stops it, and returns its process once it
// has announced.
func startUntilStopped(ctx context.Context, execer workspace.Execer) *workspace.Process {
	GinkgoHelper()
	process, err := execer.Exec(ctx, workspace.Command{
		Path: "/bin/sh",
		Args: []string{"-c", `echo ready
while :; do sleep 0.1; done`},
	})
	Expect(err).NotTo(HaveOccurred())
	ready := make([]byte, 6)
	Expect(io.ReadFull(process.Stdout, ready)).To(Equal(6))
	Expect(string(ready)).To(Equal("ready\n"))
	return process
}

var _ = Describe("The local workspace's step boundary", Label("unit"), func() {
	var (
		root    string
		from    string
		spec    workspace.Spec
		options local.Options
		ws      *local.Workspace
	)

	BeforeEach(func(ctx context.Context) {
		root = filepath.Join(GinkgoT().TempDir(), "workspaces")
		from = origin()
		options = local.Options{
			Root:     root,
			Origin:   from,
			Identity: "mill@example.test",
			Name:     "mill",
			// Short enough that a group-mode EndStep's SIGTERM-grace-SIGKILL
			// does not make every spec here wait out the 5s default.
			Grace: 50 * time.Millisecond,
		}
		ws = local.New(options)
		// A run id of its own per spec, as a ULID is per run: a step's
		// scopes are named for it, and specs run in parallel processes.
		spec = workspace.Spec{RunID: "run-" + strconv.Itoa(GinkgoParallelProcess()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36), NodeRef: "mill#12", Origin: from}
		_, err := ws.Create(ctx, spec)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx context.Context) { Expect(ws.Destroy(ctx)).To(Succeed()) })
	})

	It("gives a step's commands a scratch TMPDIR, reached the same way through Exec and SessionExec, gone when the step ends", func(ctx context.Context) {
		Expect(ws.BeginStep(ctx, 1)).To(Succeed())

		tmp := capture(ws, workspace.Command{Path: "/bin/sh", Args: []string{"-c", `printf %s "$TMPDIR"`}})
		Expect(tmp).To(BeADirectory())
		Expect(tmp).To(HavePrefix(os.TempDir()))
		Expect(tmp).NotTo(HavePrefix(root), "a TMPDIR under the run's directory is too long to hold a socket")
		// What mill's own specs build beneath a TMPDIR before they bind a
		// socket: a test's scratch directory, a run directory named by a
		// ULID, and the socket. It has to fit a unix socket's 107 bytes
		// under the TMPDIR a deployment gives a step, which in the guest
		// is a step directory under /tmp/stead-build.
		beneath := "/ginkgo1455761095/run/01jrunlifecycle0000000000a/ws.sock"
		deployed := filepath.Join("/tmp/stead-build", filepath.Base(tmp))
		Expect(len(deployed) + len(beneath)).To(BeNumerically("<=", 107))

		// SessionExec is what the harness adapter's session sidecar runs
		// through: it calls with ClearEnv true and an environment it has
		// already built itself, so the boundary's TMPDIR must be added to
		// that environment, not replace it (docs/plans/2026-09-29-mill-96.md's
		// Risks).
		out := capture(ws.SessionExec(), workspace.Command{
			Path: "/bin/sh", Args: []string{"-c", `printf '%s|%s' "$TMPDIR" "$CALLER_OWN_VAR"`},
			Env:      map[string]string{"CALLER_OWN_VAR": "kept"},
			ClearEnv: true,
		})
		Expect(out).To(Equal(tmp + "|kept"))

		// The environment the caller built and the step's two additions. In
		// scope mode, nothing systemd-run needed to reach the account's bus
		// is left behind; systemd adds only its own INVOCATION_ID.
		seen := strings.Fields(capture(ws.SessionExec(), workspace.Command{
			Path: "/bin/sh", Args: []string{"-c", `env | cut -d= -f1`},
			Env:      map[string]string{"CALLER_OWN_VAR": "kept", "PATH": os.Getenv("PATH")},
			ClearEnv: true,
		}))
		Expect(seen).To(ContainElements("CALLER_OWN_VAR", "PATH", "TMPDIR"))
		Expect(seen).NotTo(ContainElements("DBUS_SESSION_BUS_ADDRESS"))
		Expect(seen).NotTo(ContainElements("XDG_RUNTIME_DIR"))
		floor := strings.Fields(capture(ws, workspace.Command{Path: "/bin/sh", Args: []string{"-c", `env | cut -d= -f1`}}))
		Expect(floor).NotTo(ContainElements("DBUS_SESSION_BUS_ADDRESS"))

		Expect(ws.EndStep(ctx, 1, true)).To(Succeed())
		Expect(tmp).NotTo(BeADirectory())
	})

	It("treats BeginStep at an ordinal already open as a crashed attempt's leftovers, not a conflict", func(ctx context.Context) {
		Expect(ws.BeginStep(ctx, 1)).To(Succeed())
		tmp := capture(ws, workspace.Command{Path: "/bin/sh", Args: []string{"-c", `printf %s "$TMPDIR"`}})
		marker := filepath.Join(tmp, "leftover")
		Expect(os.WriteFile(marker, []byte("x"), 0o600)).To(Succeed())

		// No EndStep in between: a worker that crashed mid-step and resumes
		// starts its ordinal count over at 1 (local does not implement
		// workspace.StepResumer), which can collide with the crashed
		// attempt's own leftovers under the same name.
		Expect(ws.BeginStep(ctx, 1)).To(Succeed())

		again := capture(ws, workspace.Command{Path: "/bin/sh", Args: []string{"-c", `printf %s "$TMPDIR"`}})
		Expect(again).To(Equal(tmp))
		Expect(marker).NotTo(BeAnExistingFile())
	})

	It("ends what a crashed worker's attempt at a step left running, when a resumed worker begins that step again", func(ctx context.Context) {
		requireUserScope(ctx)

		By("given a step whose command is still running in its scope when its worker dies")
		Expect(ws.BeginStep(ctx, 1)).To(Succeed())
		crashed := startUntilStopped(ctx, ws.SessionExec())

		By("when a resumed worker attaches to the run and begins the same step")
		resumed := local.New(options)
		_, err := resumed.Attach(ctx, spec)
		Expect(err).NotTo(HaveOccurred())
		Expect(resumed.BeginStep(ctx, 1)).To(Succeed())

		By("then the crashed attempt's command has stopped, and the new attempt runs")
		_, _ = io.Copy(io.Discard, crashed.Stdout)
		_, _ = io.Copy(io.Discard, crashed.Stderr)
		Expect(crashed.Wait().Status).NotTo(BeZero())
		Expect(capture(resumed, workspace.Command{Path: "/bin/sh", Args: []string{"-c", "echo again"}})).To(Equal("again"))
		Expect(resumed.EndStep(ctx, 1, true)).To(Succeed())
	})

	It("ends every process a step's session started, including what it backgrounded, when the step ends", func(ctx context.Context) {
		Expect(ws.BeginStep(ctx, 1)).To(Succeed())

		pidFile := filepath.Join(GinkgoT().TempDir(), "child.pid")
		process, err := ws.SessionExec().Exec(ctx, workspace.Command{
			Path: "/bin/sh",
			Args: []string{"-c", `sleep 600 & echo $! > ` + pidFile + `
echo ready
while :; do sleep 0.1; done`},
		})
		Expect(err).NotTo(HaveOccurred())
		ready := make([]byte, 6)
		Expect(io.ReadFull(process.Stdout, ready)).To(Equal(6))
		Expect(string(ready)).To(Equal("ready\n"))
		raw, err := os.ReadFile(pidFile) //nolint:gosec // the spec's own scratch file
		Expect(err).NotTo(HaveOccurred())
		child, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		Expect(err).NotTo(HaveOccurred())

		Expect(ws.EndStep(ctx, 1, true)).To(Succeed())

		Expect(io.Copy(io.Discard, process.Stdout)).Error().NotTo(HaveOccurred())
		Expect(io.Copy(io.Discard, process.Stderr)).Error().NotTo(HaveOccurred())
		process.Wait()

		Eventually(func() bool {
			return errors.Is(syscall.Kill(child, 0), syscall.ESRCH)
		}, time.Second, 20*time.Millisecond).Should(BeTrue(), "the backgrounded process outlived the step")
	})

	It("leaves $ in a scoped command to the command, with no warning from systemd, when this account has a systemd --user session", func(ctx context.Context) {
		requireUserScope(ctx)

		Expect(ws.BeginStep(ctx, 1)).To(Succeed())
		process, err := ws.Exec(ctx, workspace.Command{
			Path: "/bin/sh",
			Args: []string{"-c", `for f in a b; do echo "${f}"; done; echo "$1"`, "sh", "$HOME"},
		})
		Expect(err).NotTo(HaveOccurred())
		_ = process.Stdin.Close()
		out, err := io.ReadAll(process.Stdout)
		Expect(err).NotTo(HaveOccurred())
		errOut, err := io.ReadAll(process.Stderr)
		Expect(err).NotTo(HaveOccurred())
		Expect(process.Wait().Status).To(BeZero(), "stderr: %s", errOut)

		Expect(string(out)).To(Equal("a\nb\n$HOME\n"))
		Expect(string(errOut)).NotTo(ContainSubstring("environment variable"))
		Expect(ws.EndStep(ctx, 1, true)).To(Succeed())
	})

	It("reaches a grandchild that detached into a session of its own, when this account has a systemd --user session", func(ctx context.Context) {
		requireUserScope(ctx)

		Expect(ws.BeginStep(ctx, 1)).To(Succeed())
		pidFile := filepath.Join(GinkgoT().TempDir(), "child.pid")
		// The grandchild's output goes nowhere, so the step's own stdout
		// closes when the step's shell exits, as a daemon's would.
		process, err := ws.SessionExec().Exec(ctx, workspace.Command{
			Path: "/bin/sh",
			Args: []string{"-c", `setsid sleep 600 >/dev/null 2>&1 & echo $! > ` + pidFile + `
echo ready`},
		})
		Expect(err).NotTo(HaveOccurred())
		ready := make([]byte, 6)
		Expect(io.ReadFull(process.Stdout, ready)).To(Equal(6))
		Expect(io.Copy(io.Discard, process.Stdout)).Error().NotTo(HaveOccurred())
		Expect(io.Copy(io.Discard, process.Stderr)).Error().NotTo(HaveOccurred())
		process.Wait()
		raw, err := os.ReadFile(pidFile) //nolint:gosec // the spec's own scratch file
		Expect(err).NotTo(HaveOccurred())
		child, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		Expect(err).NotTo(HaveOccurred())

		Expect(ws.EndStep(ctx, 1, true)).To(Succeed())

		Eventually(func() bool {
			return errors.Is(syscall.Kill(child, 0), syscall.ESRCH)
		}, 2*time.Second, 20*time.Millisecond).Should(BeTrue(), "the detached grandchild outlived the scope")
	})
})
