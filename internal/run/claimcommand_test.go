package run_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/harness"
	"github.com/steading-ai/mill/internal/harness/fake"
	"github.com/steading-ai/mill/internal/run"
	"github.com/steading-ai/mill/internal/testsupport"
)

// claimScript is a claim command whose answer a spec changes while the worker
// runs: the script is whatever was last written to it.
type claimScript struct{ path string }

func newClaimScript(body string) claimScript {
	GinkgoHelper()
	script := claimScript{path: filepath.Join(GinkgoT().TempDir(), "may-claim")}
	script.answer(body)
	return script
}

// answer replaces the script by rename, so a worker never runs half of one.
func (s claimScript) answer(body string) {
	GinkgoHelper()
	next := s.path + ".next"
	Expect(os.WriteFile(next, []byte("#!/bin/sh\n"+body+"\n"), 0o700)).To(Succeed()) //nolint:gosec // a spec's own scratch script
	Expect(os.Rename(next, s.path)).To(Succeed())
}

func (s claimScript) command() *run.ClaimCommand { return run.ParseClaimCommand(s.path) }

var _ = Describe("What the claim command says", Label("unit"), func() {
	DescribeTable("is a reason fit for a terminal and a proto string",
		func(ctx SpecContext, body, want string) {
			holding, err := newClaimScript(body + "\nexit 75").command().Probe(ctx)

			Expect(err).NotTo(HaveOccurred())
			Expect(utf8.ValidString(holding)).To(BeTrue())
			Expect(holding).To(Equal(want))
		},
		Entry("bytes that are not UTF-8", `printf 'caf\351 busy\n'`, "caf\uFFFD busy"),
		Entry("a character cut by the output limit", `printf '%01023d\303\251' 0`, strings.Repeat("0", 1023)+"\uFFFD"),
		Entry("terminal control characters", `printf '\033]0;owned\007busy\ttoday\233\r\n'`, "]0;ownedbusy today\uFFFD"),
		Entry("nothing but control characters", `printf '\033\007\n'`, "the claim command gave no reason"),
	)

	It("names the signal that killed the command", func(ctx SpecContext) {
		_, err := newClaimScript("kill -TERM $$").command().Probe(ctx)

		Expect(err).To(MatchError("the claim command failed: killed by signal 15 (terminated)"))
	})

	It("closes the output of a process that left the group, once it gives up on it", func(ctx SpecContext) {
		// perl leaves its group on both systems the specs run on. It writes
		// until a write fails, which it does once nothing holds the read end,
		// and marks that. It gives up unmarked after 10s.
		closed := filepath.Join(GinkgoT().TempDir(), "closed")
		command := newClaimScript(`perl -e 'setpgrp; $SIG{PIPE}="IGNORE"; $|=1; for (1..200) { unless (print ".") { open F, ">", $ARGV[0]; exit } select undef, undef, undef, 0.05 }' ` + closed + ` &
wait`).command()
		command.Timeout = 500 * time.Millisecond

		_, err := command.Probe(ctx)

		Expect(err).To(MatchError(ContainSubstring("no answer within 500ms")))
		Eventually(closed, 5*time.Second, 50*time.Millisecond).Should(BeAnExistingFile())
	})
})

var _ = Describe("The claim command", Label(testsupport.DBLabel), func() {
	var f *fixture
	var ctx context.Context

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)
		f = start(ctx)
	})

	quick := func(o *run.Options) {
		o.Interval = time.Second
		o.Grace = 5 * time.Second
	}

	// held starts a worker behind command, over a ready node, and reports
	// the worker, its output and the count of claims it made.
	held := func(command *run.ClaimCommand) (*run.Worker, string, *bytes.Buffer, *counting) {
		GinkgoHelper()
		node := f.node(ctx, "a fix behind the claim command", "Change the README's first line.")
		f.script(f.quickFixScripts()...)
		journal := &bytes.Buffer{}
		client, counter := f.counted()
		worker := f.workerOver(f.runner(quick, func(o *run.Options) { o.Skift = client }),
			func(o *run.WorkerOptions) {
				o.ClaimCommand = command
				o.ClaimInterval = 50 * time.Millisecond
				o.Wait = time.Second
				o.Out = journal
			})
		done := startWorker(ctx, worker)
		DeferCleanup(func() {
			worker.Drain()
			Eventually(done, time.Minute).Should(Receive())
		})
		return worker, node, journal, counter
	}

	It("claims nothing on exit 75, reports the reason, and claims once the command says go", func() {
		script := newClaimScript("echo 'someone is using the machine'\nexit 75")
		worker, node, journal, counter := held(script.command())

		Eventually(worker.ClaimHold, 5*time.Second, 20*time.Millisecond).Should(Equal("someone is using the machine"))
		Expect(worker.State()).To(Equal(millv1.WorkerState_WORKER_STATE_WAITING_ON_CLAIM_COMMAND))
		Consistently(counter.claims.Load, time.Second, 100*time.Millisecond).Should(BeZero())

		script.answer("exit 0")

		Eventually(func() skiftv1.Status { return f.statusOf(ctx, node) }, 2*time.Minute, 100*time.Millisecond).
			Should(Equal(skiftv1.Status_STATUS_DONE))
		Expect(worker.ClaimHold()).To(BeEmpty())
		Expect(worker.State()).To(Equal(millv1.WorkerState_WORKER_STATE_CLAIMING))
		worker.Drain()
		Eventually(worker.State, time.Minute).Should(Equal(millv1.WorkerState_WORKER_STATE_IDLE))
		Expect(strings.Count(journal.String(), "not claiming: someone is using the machine")).To(Equal(1),
			"said once per change, not at every ask")
		Expect(journal.String()).To(ContainSubstring("claiming again"))
	})

	DescribeTable("claims nothing when the command does not answer 0 or 75",
		func(command func() *run.ClaimCommand, reason string) {
			worker, _, _, counter := held(command())

			Eventually(worker.ClaimHold, 5*time.Second, 20*time.Millisecond).Should(ContainSubstring(reason))
			Expect(worker.State()).To(Equal(millv1.WorkerState_WORKER_STATE_WAITING_ON_CLAIM_COMMAND))
			Consistently(counter.claims.Load, time.Second, 100*time.Millisecond).Should(BeZero())
		},
		Entry("another exit status", func() *run.ClaimCommand {
			return newClaimScript("echo 'no config file' >&2\nexit 1").command()
		}, "the claim command failed: exit 1: no config file"),
		Entry("a command that is not there", func() *run.ClaimCommand {
			return run.ParseClaimCommand("/nonexistent/may-claim")
		}, "the claim command failed"),
		Entry("a command that does not answer in time", func() *run.ClaimCommand {
			command := newClaimScript("sleep 60").command()
			command.Timeout = 200 * time.Millisecond
			return command
		}, "no answer within 200ms"),
	)

	It("is killed by a stop, which ends the worker at once", func() {
		pidFile := filepath.Join(GinkgoT().TempDir(), "pid")
		script := newClaimScript("sleep 60 &\necho $! > " + pidFile + "\nwait")
		worker := f.workerOver(f.runner(quick), func(o *run.WorkerOptions) { o.ClaimCommand = script.command() })
		done := startWorker(ctx, worker)

		var child int
		Eventually(func() (err error) {
			body, err := os.ReadFile(pidFile)
			if err != nil {
				return err
			}
			child, err = strconv.Atoi(strings.TrimSpace(string(body)))
			return err
		}, 5*time.Second, 20*time.Millisecond).Should(Succeed())

		worker.Drain()

		Eventually(done, 5*time.Second).Should(Receive(BeNil()))
		Eventually(func() error { return syscall.Kill(child, 0) }, 5*time.Second, 20*time.Millisecond).
			Should(MatchError(syscall.ESRCH), "what the command started dies with it")
	})

	It("is asked before a restarted worker picks its own run back up", func() {
		By("given one node held under this worker")
		node := f.node(ctx, "the interrupted fix", "Change the README's first line.")
		var setup *run.Worker
		f.script(ok("context gathered"), fake.Script{
			Terminal: fake.Terminal("the change is made", nil, usage(20)),
			Do:       func(harness.Session) { setup.Drain() },
		})
		setup = f.workerOver(f.runner(quick))
		Eventually(startWorker(ctx, setup), time.Minute).Should(Receive(BeNil()))
		runID := f.runOfRef(ctx, node).GetId()

		By("when the next worker starts while the command says not now")
		script := newClaimScript("echo later\nexit 75")
		f.script(fake.Script{Hold: true, Cancelled: fake.Terminal("stopped", nil, nil)})
		client, counter := f.counted()
		journal := &bytes.Buffer{}
		next := f.workerOver(f.runner(quick, func(o *run.Options) { o.Skift = client }),
			func(o *run.WorkerOptions) {
				o.ClaimCommand = script.command()
				o.ClaimInterval = 50 * time.Millisecond
				o.Out = journal
			})
		killable, kill := context.WithCancel(ctx)
		resumed := startWorker(killable, next)
		DeferCleanup(func() {
			kill()
			Eventually(resumed, time.Minute).Should(Receive())
		})

		By("then the run is left alone")
		Eventually(next.ClaimHold, 5*time.Second, 20*time.Millisecond).Should(Equal("later"))
		Consistently(counter.claims.Load, time.Second, 100*time.Millisecond).Should(BeZero())

		By("and it is the first thing claimed once the command says go")
		script.answer("exit 0")
		Eventually(f.harness.Calls, time.Minute, 100*time.Millisecond).Should(HaveLen(1))
		Expect(f.runOfRef(ctx, node).GetId()).To(Equal(runID), "the same run, not a new claim")
		Expect(journal.String()).To(ContainSubstring("resumed " + node + ", last updated"))
	})
})
