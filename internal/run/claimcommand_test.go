package run_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/evidence"
	"github.com/steading-ai/mill/internal/harness"
	"github.com/steading-ai/mill/internal/harness/fake"
	"github.com/steading-ai/mill/internal/run"
	"github.com/steading-ai/mill/internal/testsupport"
)

// claimSchema is one of the published contracts of the claim command.
func claimSchema(which string) string {
	GinkgoHelper()
	body, err := os.ReadFile(filepath.Join("..", "..", "docs", "schemas", "claim-command-"+which+".schema.json"))
	Expect(err).NotTo(HaveOccurred())
	return string(body)
}

// claimInputs is what a command that appends its standard input to path was
// sent, one object for each time it was asked, each held to the input schema.
func claimInputs(path string) []map[string]any {
	GinkgoHelper()
	body, err := os.ReadFile(path) //nolint:gosec // a spec's own scratch file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	Expect(err).NotTo(HaveOccurred())
	var inputs []map[string]any
	// The last line may be half written; every whole one ends in a newline.
	lines := strings.Split(string(body), "\n")
	for _, line := range lines[:len(lines)-1] {
		var input map[string]any
		Expect(json.Unmarshal([]byte(line), &input)).To(Succeed())
		Expect(evidence.ValidateJSON(claimSchema("input"), input)).To(Succeed())
		inputs = append(inputs, input)
	}
	return inputs
}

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
		Entry("a character cut by the reason limit", `printf '%01023d\303\251' 0`, strings.Repeat("0", 1023)+"\uFFFD"),
		Entry("terminal control characters", `printf '\033]0;owned\007busy\ttoday\233\r\n'`, "]0;ownedbusy today\uFFFD"),
		Entry("nothing but control characters", `printf '\033\007\n'`, "the claim command gave no reason"),
	)

	DescribeTable("claims",
		func(ctx SpecContext, body string) {
			holding, err := newClaimScript(body).command().Probe(ctx)

			Expect(err).NotTo(HaveOccurred())
			Expect(holding).To(BeEmpty())
		},
		Entry("on exit 0 with nothing said", "exit 0"),
		Entry("on exit 0 with text that is not an object", "echo 'fine by me'"),
		Entry("on exit 0 with more text than an answer may be", "printf '%010000d' 0"),
		Entry("when the answer says claim", `echo '{"decision": "claim"}'`),
		Entry("when the answer has fields mill does not know", `echo '{"decision": "claim", "priority": 3}'`),
		Entry("when the command closes its input unread", "exec <&-\nexit 0"),
	)

	DescribeTable("waits",
		func(ctx SpecContext, body, want string) {
			holding, err := newClaimScript(body).command().Probe(ctx)

			Expect(err).NotTo(HaveOccurred())
			Expect(holding).To(Equal(want))
		},
		Entry("when the answer says wait", `echo '{"decision": "wait", "reason": "quota spent"}'`, "quota spent"),
		Entry("when the answer is indented and spread over lines",
			`printf '\n  {\n"decision": "wait",\n"reason": "quota spent"\n}\n'`, "quota spent"),
		Entry("when the answer gives no reason", `echo '{"decision": "wait"}'`, "the claim command gave no reason"),
		Entry("when the reason is null", `echo '{"decision": "wait", "reason": null}'`, "the claim command gave no reason"),
		Entry("with only the first line of the reason, without control characters",
			`printf '%s\n' '{"decision": "wait", "reason": "busy\u0007\ttoday\nsecond line"}'`, "busy today"),
		Entry("with a long reason cut to 1 KiB",
			`printf '{"decision": "wait", "reason": "%04000d"}' 0`, strings.Repeat("0", 1024)),
		Entry("on exit 75 with the reason of an answer", `echo '{"decision": "wait", "reason": "quota spent"}'
exit 75`, "quota spent"),
		Entry("on exit 75 whatever the answer decides", `echo '{"decision": "claim", "reason": "quota spent"}'
exit 75`, "quota spent"),
		Entry("on exit 75 with the first line of an object that is no answer", `echo '{"why": "quota"}'
exit 75`, `{"why": "quota"}`),
	)

	DescribeTable("fails closed on an answer it cannot use",
		func(ctx SpecContext, body, want string) {
			_, err := newClaimScript(body).command().Probe(ctx)

			Expect(err).To(MatchError(HavePrefix("the claim command failed: " + want)))
		},
		Entry("text before the object", `echo checking
echo '{"decision": "wait"}'`, "exit 0 with text before the JSON answer"),
		Entry("invalid JSON", `echo '{"decision": '`, "exit 0: the answer is not valid JSON"),
		Entry("text after the object", `echo '{"decision": "claim"}'
echo done`, "exit 0: the answer is not valid JSON"),
		Entry("no decision", `echo '{}'`, `exit 0: the answer has no "decision"`),
		Entry("a misspelt key", `echo '{"Decision": "claim"}'`, `exit 0: the answer has no "decision"`),
		Entry("an unknown decision", `echo '{"decision": "later"}'`,
			`exit 0: "decision" is "later", not "claim" or "wait"`),
		Entry("a reason that is not a string", `echo '{"decision": "claim", "reason": 3}'`,
			`exit 0: "reason" is not a string`),
		Entry("an object longer than an answer may be", `printf '{"decision": "claim", "pad": "%09000d"}' 0`,
			"exit 0 with an answer longer than 8192 bytes"),
		Entry("another exit status, whatever the answer says", `echo '{"decision": "claim"}'
exit 1`, "exit 1"),
	)

	It("probes with a claim event and no filters", func(ctx SpecContext) {
		sent := filepath.Join(GinkgoT().TempDir(), "sent")

		_, err := newClaimScript("cat >>" + sent).command().Probe(ctx)

		Expect(err).NotTo(HaveOccurred())
		Expect(claimInputs(sent)).To(Equal([]map[string]any{
			{"event": "claim", "projects": []any{}, "labels": []any{}, "running": float64(0)},
		}))
	})

	It("documents examples that match the published schemas", func() {
		body, err := os.ReadFile(filepath.Join("..", "..", "docs", "tools.md"))
		Expect(err).NotTo(HaveOccurred())
		_, section, found := strings.Cut(string(body), "**`claim_command` decides")
		Expect(found).To(BeTrue())
		section, _, found = strings.Cut(section, "**skift is reached")
		Expect(found).To(BeTrue())

		examples := regexp.MustCompile("(?s)```json\n(.*?)```").FindAllStringSubmatch(section, -1)
		Expect(examples).To(HaveLen(2))
		for i, which := range []string{"input", "output"} {
			var document any
			Expect(json.Unmarshal([]byte(examples[i][1]), &document)).To(Succeed())
			Expect(evidence.ValidateJSON(claimSchema(which), document)).To(Succeed(), which)
		}
	})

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

	It("is sent the event, the worker's filters and the runs it has in flight", func() {
		sent := filepath.Join(GinkgoT().TempDir(), "sent")
		f.labelledNode(ctx, "a fix that stays in flight", "Change the README's first line.", "tonight")
		f.script(fake.Script{Hold: true, Cancelled: fake.Terminal("stopped", nil, nil)})
		worker := f.workerOver(f.runner(quick), func(o *run.WorkerOptions) {
			o.ClaimCommand = newClaimScript("cat >>" + sent).command()
			o.Projects = []string{project}
			o.Labels = []string{"tonight"}
			o.Concurrency = 2
			o.Wait = time.Second
		})
		killable, kill := context.WithCancel(ctx)
		done := startWorker(killable, worker)
		DeferCleanup(func() {
			kill()
			Eventually(done, time.Minute).Should(Receive())
		})

		input := func(running int) map[string]any {
			return map[string]any{
				"event": "claim", "projects": []any{project}, "labels": []any{"tonight"}, "running": float64(running),
			}
		}
		Eventually(func() []map[string]any { return claimInputs(sent) }, time.Minute, 100*time.Millisecond).
			Should(ContainElement(input(1)))
		Expect(claimInputs(sent)[0]).To(Equal(input(0)))
	})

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
		sent := filepath.Join(GinkgoT().TempDir(), "sent")
		script := newClaimScript("cat >>" + sent + "\necho later\nexit 75")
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

		Expect(claimInputs(sent)).NotTo(BeEmpty())
		Expect(claimInputs(sent)[0]).To(Equal(map[string]any{
			"event": "resume", "projects": []any{}, "labels": []any{}, "running": float64(0),
		}))

		By("and it is the first thing claimed once the command says go")
		script.answer("exit 0")
		Eventually(f.harness.Calls, time.Minute, 100*time.Millisecond).Should(HaveLen(1))
		Expect(f.runOfRef(ctx, node).GetId()).To(Equal(runID), "the same run, not a new claim")
		Expect(journal.String()).To(ContainSubstring("resumed " + node + ", last updated"))
	})
})
