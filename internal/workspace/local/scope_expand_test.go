package local_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/steading-ai/mill/internal/workspace"
	"github.com/steading-ai/mill/internal/workspace/local"
)

// The ways a stubbed systemd-run can answer, as shell that runs before the
// stub gets to the command. The refusal's wording is what systemd-run 249
// and 252 print for the switch.
const (
	takesSwitch    = ""
	predatesSwitch = `case "$*" in *--expand-environment=*) echo "systemd-run: unrecognized option '--expand-environment=no'" >&2; exit 1;; esac
`
	noBus = `echo 'Failed to connect to bus: No medium found' >&2; exit 1
`
	// failsFirst fails the first call for a reason that has nothing to do
	// with the switch, and answers every later one.
	failsFirst = `[ "$(wc -l < "$0.log")" -gt 1 ] || { echo 'Failed to start transient scope unit: Connection timed out' >&2; exit 1; }
`
)

// systemdRunStub is a stand-in `systemd-run --scope` that needs no systemd:
// it logs every argument list beside itself, answers as answer says, and
// otherwise runs the command after `--`, as a scope would.
func systemdRunStub(answer string) string {
	return `#!/bin/sh
echo "$*" >> "$0.log"
` + answer + `while [ "$1" != "--" ]; do shift; done
shift
exec "$@"
`
}

var _ = Describe("The local workspace's scope kill mode and --expand-environment", Label("unit"), func() {
	var (
		runs    string // the stub's log: one line per systemd-run invocation
		notices bytes.Buffer
		options local.Options
		spec    workspace.Spec
	)

	// stubSystemd puts a fake systemd-run and systemctl first on the PATH,
	// so what the probe finds is the spec's choice on any host.
	stubSystemd := func(answer string) {
		GinkgoHelper()
		bin := GinkgoT().TempDir()
		runs = filepath.Join(bin, "systemd-run.log")
		Expect(os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(systemdRunStub(answer)), 0o700)).To(Succeed()) //nolint:gosec // an executable stub
		Expect(os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o700)).To(Succeed())    //nolint:gosec // an executable stub

		// The spawner looks a bare command name up on this process's own
		// PATH, and the floor it hands the child is cut from it at New.
		GinkgoT().Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}

	begin := func(ctx context.Context) *local.Workspace {
		GinkgoHelper()
		ws := local.New(options)
		_, err := ws.Create(ctx, spec)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx context.Context) { Expect(ws.Destroy(ctx)).To(Succeed()) })
		Expect(ws.BeginStep(ctx, 1)).To(Succeed())
		return ws
	}

	systemdRuns := func() []string {
		GinkgoHelper()
		raw, err := os.ReadFile(runs) //nolint:gosec // the spec's own scratch file
		Expect(err).NotTo(HaveOccurred())
		return strings.Split(strings.TrimSpace(string(raw)), "\n")
	}

	BeforeEach(func() {
		notices.Reset()
		from := origin()
		options = local.Options{
			Root:     filepath.Join(GinkgoT().TempDir(), "workspaces"),
			Origin:   from,
			Identity: "mill@example.test",
			Name:     "mill",
			Grace:    50 * time.Millisecond,
			Notices:  &notices,
		}
		spec = workspace.Spec{RunID: "run-" + strconv.Itoa(GinkgoParallelProcess()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36), NodeRef: "mill#12", Origin: from}
	})

	// runStep runs one command in the step that is open.
	runStep := func(ws *local.Workspace) {
		GinkgoHelper()
		Expect(capture(ws, workspace.Command{Path: "/bin/sh", Args: []string{"-c", `for f in a b; do printf %s "${f}"; done`}})).To(Equal("ab"))
	}

	It("tells systemd-run not to expand $ in a scoped command, in the probe and in every step", func(ctx context.Context) {
		stubSystemd(takesSwitch)
		runStep(begin(ctx))

		invocations := systemdRuns()
		Expect(invocations).To(HaveLen(2), "the probe, then the step's command")
		for _, invocation := range invocations {
			Expect(invocation).To(ContainSubstring("--scope"))
			Expect(invocation).To(ContainSubstring("--expand-environment=no"))
		}
		Expect(notices.String()).To(BeEmpty())
	})

	It("keeps scope mode on a systemd that predates the switch, and runs without it", func(ctx context.Context) {
		stubSystemd(predatesSwitch)
		runStep(begin(ctx))

		invocations := systemdRuns()
		Expect(invocations).To(HaveLen(3), "the probe with the switch, the probe without it, then the step's command")
		Expect(invocations[2]).To(ContainSubstring("--scope"), "the step still runs in a scope")
		Expect(invocations[2]).NotTo(ContainSubstring("--expand-environment"))
		Expect(notices.String()).To(BeEmpty(), "nothing is lost: that systemd does not expand")
	})

	DescribeTable("falls back to process groups when the probe's scope fails, and says why once",
		func(ctx context.Context, answer string, probes int, why string) {
			stubSystemd(answer)
			ws := begin(ctx)
			runStep(ws)
			Expect(ws.EndStep(ctx, 1, true)).To(Succeed())
			Expect(ws.BeginStep(ctx, 2)).To(Succeed())
			runStep(ws)

			Expect(systemdRuns()).To(HaveLen(probes), "only probes, no step in a scope")
			Expect(strings.Count(notices.String(), "\n")).To(Equal(1), notices.String())
			Expect(notices.String()).To(ContainSubstring(spec.RunID))
			Expect(notices.String()).To(ContainSubstring("process group"))
			Expect(notices.String()).To(ContainSubstring(why))
		},
		Entry("with no user bus", noBus, 1, "No medium found"),
		Entry("with no user bus, on a systemd that predates the switch", predatesSwitch+noBus, 2, "No medium found"),
		Entry("with a failure that would have passed on a second try, which is not taken for an old systemd", failsFirst, 1, "Connection timed out"),
	)
})
