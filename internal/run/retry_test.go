package run_test

import (
	"context"
	"strings"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/harness/fake"
	"github.com/steading-ai/mill/internal/run"
	"github.com/steading-ai/mill/internal/testsupport"
)

// Retries are the step's own: docs/domain-model.md §Step, "retries first,
// then on_failure". A step that fails is asked again, in the same session,
// with what the last attempt failed on as its next prompt; nothing is
// superseded and no other step is implicated. Only when the attempts are
// spent is `on_failure` read at all.
//
// And what the breaker files when they are spent has to carry the span:
// the step that parks is regularly not the step that caused it.

var _ = Describe("Retries are the step's own", Label(testsupport.DBLabel), func() {
	var f *fixture
	var ctx context.Context

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)
		f = start(ctx)
		f.node(ctx, "one line change", "Change the README's first line.")
	})

	It("A step retries itself before anything else happens", func() {
		By("given a skill step with retries 2 and no on_failure")
		const reviewModel = "twice-unhappy"
		workflow := f.retriedReview(ctx, reviewModel, 2, nil)

		By("when its session fails twice and succeeds on the third attempt")
		adapter := &reviewer{model: reviewModel, commits: f.commits, until: 2}
		Expect(f.runner(withHarness(adapter), func(o *run.Options) { o.Workflow = workflow }).
			Execute(ctx, f.nodeRef)).To(Succeed())

		By("then the step closes on attempt 3")
		detail := f.inspect(ctx)
		attempts := stepRuns(detail, "review")
		Expect(attempts).To(HaveLen(3))
		Expect(attempts[0].GetStatus()).To(Equal(millv1.StepRunStatus_STEP_RUN_STATUS_FAILED))
		Expect(attempts[1].GetStatus()).To(Equal(millv1.StepRunStatus_STEP_RUN_STATUS_FAILED))
		Expect(attempts[2].GetStatus()).To(Equal(millv1.StepRunStatus_STEP_RUN_STATUS_CLOSED))
		Expect(attempts[2].GetAttempt()).To(Equal(int64(3)))
		Expect(closedSteps(detail)).To(HaveKey("review"))

		By("and no other step was superseded")
		for _, d := range detail.GetSteps() {
			Expect(d.GetStepRun().GetStatus()).
				NotTo(Equal(millv1.StepRunStatus_STEP_RUN_STATUS_SUPERSEDED),
					"%s attempt %d", d.GetStepRun().GetStepName(), d.GetStepRun().GetAttempt())
		}
		Expect(stepRuns(detail, "implement")).To(HaveLen(1))

		// Each attempt after the first was given the last one's final
		// message: the retry carries feedback exactly as a revise does.
		prompts := adapter.reviewPrompts()
		Expect(prompts).To(HaveLen(3))
		Expect(prompts[0]).NotTo(ContainSubstring("the change still does the wrong thing"))
		Expect(prompts[1]).To(ContainSubstring("round 1: the change still does the wrong thing"))
		Expect(prompts[2]).To(ContainSubstring("round 2: the change still does the wrong thing"))
	})

	It("A check step with retries 1 and no on_failure runs twice before parking", func() {
		// clean-tree with nothing to fall back on: no revise target, one
		// retry, and a command that never passes.
		workflow := f.variant(ctx, "twice-checked", func(definition *millv1.Workflow) {
			check := stepOf(definition, "clean-tree")
			check.GetCheck().Command = []string{"false"}
			check.OnFailure = nil
			check.Retries = 1
		})
		f.script(f.quickFixScripts()...)

		Expect(f.runner(func(o *run.Options) { o.Workflow = workflow }).
			Execute(ctx, f.nodeRef)).To(Succeed())

		detail := f.inspect(ctx)
		Expect(stepRuns(detail, "clean-tree")).To(HaveLen(2))
		// Nothing was sent back: the step had no on_failure to send it
		// anywhere, and the second failure is the breaker's.
		Expect(stepRuns(detail, "implement")).To(HaveLen(1))
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_PARKED))
		Expect(f.runOf(ctx).GetParkedReason()).To(Equal(millv1.ParkedReason_PARKED_REASON_RETRIES))
	})

	It("The breaker tells the whole story", func() {
		By("given a workflow whose clean-tree check fails because commit produced no commit")
		// The commit session says it cannot proceed and leaves the tree as
		// it found it; the check that follows is the one that fails. Its
		// own retries are 0, so revise.go consults on_failure once per set
		// of retries: the first failure revises commit, and the second —
		// with no attempts left to spend — parks. Two rounds is every
		// round this workflow's clean-tree can ever have.
		workflow := f.variant(ctx, "unclean-fix", func(definition *millv1.Workflow) {
			stepOf(definition, "clean-tree").GetCheck().Command =
				[]string{"sh", "-c", "echo 'the tree is dirty: README.md' >&2; exit 1"}
		})
		f.script(
			fake.Script{Terminal: fake.Terminal("context gathered", nil, usage(10)), Do: f.commits},
			fake.Script{Terminal: fake.Terminal("the change is made", nil, usage(20)), Do: f.commits},
			fake.Script{Terminal: fake.Terminal(
				"Round 1: I cannot proceed. Committing this change requires approval.",
				nil, usage(5)), Do: f.commits},
			fake.Script{Terminal: fake.Terminal(
				"Round 2: I cannot proceed. Committing this change requires approval.",
				nil, usage(5)), Do: f.commits},
		)

		By("when the run parks")
		Expect(f.runner(func(o *run.Options) { o.Workflow = workflow }).
			Execute(ctx, f.nodeRef)).To(Succeed())
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_PARKED))
		body := f.theGate(ctx).GetBody()

		By("then the gate body contains the commit session's final message from every round")
		Expect(body).To(ContainSubstring("Round 1: I cannot proceed."))
		Expect(body).To(ContainSubstring("Round 2: I cannot proceed."))

		By("and the clean-tree stderr from every round")
		rounds := len(stepRuns(f.inspect(ctx), "clean-tree"))
		Expect(rounds).To(BeNumerically(">", 1))
		Expect(strings.Count(body, "the tree is dirty: README.md")).
			To(BeNumerically(">=", rounds), "one for every attempt of the check")
	})
})

// A person who sends work back pays for a fresh set of attempts, as one who
// answers a park gate does. The workflow's own revise supersedes the same
// rows and pays for nothing (docs/domain-model.md §Step).
var _ = Describe("Retries after a person's rerun", Label(testsupport.DBLabel), func() {
	var f *fixture
	var ctx context.Context

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)
		f = start(ctx)
		f.node(ctx, "one line change", "Change the README's first line.")
	})

	unhappy := failed("the suite is red")
	fine := ok("the suite is green")

	// checked is quick-fix with a merge gate that always asks, and before it
	// a review that revises implement once and has no retries of its own.
	checked := func(options ...func(*run.Options)) *run.Runner {
		GinkgoHelper()
		workflow := f.variant(ctx, "checked-fix", func(definition *millv1.Workflow) {
			review := reviewStep(stepOf(definition, "implement").GetSkill())
			review.Retries = 0
			insertAfter(definition, "clean-tree", review)
			stepOf(definition, "merge").GetGate().Auto = "false"
		})
		return f.runner(append(options, func(o *run.Options) { o.Workflow = workflow })...)
	}
	// rounds scripts one pass from implement to the pull request per review,
	// each ending in that review, and a session for the `pr` step after one
	// that passes.
	work := func() fake.Script {
		return fake.Script{Terminal: fake.Terminal("work", nil, usage(1)), Do: f.commits}
	}
	rounds := func(reviews ...fake.Script) []fake.Script {
		var scripts []fake.Script
		for _, review := range reviews {
			scripts = append(scripts, work(), work(), review)
			if review.Terminal.Exit.Status == 0 {
				scripts = append(scripts, work())
			}
		}
		return scripts
	}
	rerun := func() {
		GinkgoHelper()
		_, err := f.store.Rerun(ctx, connect.NewRequest(&millv1.RerunRequest{
			RunId: f.runOf(ctx).GetId(), FromStep: "implement", Reason: "not like this",
		}))
		Expect(err).NotTo(HaveOccurred())
	}
	// sendBack reruns from implement and completes the gate the run waited
	// on, which is what a person does to have the work redone.
	sendBack := func() {
		GinkgoHelper()
		gates := f.gatesOn(ctx)
		rerun()
		f.approveGate(ctx, gates[len(gates)-1].GetReference())
	}
	// used is what `mill explain` says of the review.
	used := func() int64 {
		GinkgoHelper()
		history, err := f.store.History(ctx, connect.NewRequest(&millv1.HistoryRequest{Id: f.runOf(ctx).GetId()}))
		Expect(err).NotTo(HaveOccurred())
		return run.AttemptsUsed(history.Msg.GetEvents(), f.inspect(ctx), "review")
	}

	It("a step with no retries still sends the work back the first time it fails", func() {
		f.script(append([]fake.Script{work()}, rounds(fine, unhappy, fine)...)...)
		runner := checked()
		Expect(runner.Execute(ctx, f.nodeRef)).To(Succeed())
		Expect(used()).To(Equal(int64(1)))
		sendBack()
		Expect(used()).To(BeZero(), "the person paid for the attempt so far")

		Expect(runner.Execute(ctx, f.nodeRef)).To(Succeed())

		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_WAITING), "the gate asks again")
		Expect(stepRuns(f.inspect(ctx), "implement")).To(HaveLen(3), "the first, the person's, and the review's")
		Expect(used()).To(Equal(int64(2)))
	})

	It("and again after a second rerun", func() {
		f.script(append([]fake.Script{work()}, rounds(fine, unhappy, fine, unhappy, fine)...)...)
		runner := checked()
		Expect(runner.Execute(ctx, f.nodeRef)).To(Succeed())
		for range 2 {
			sendBack()
			Expect(runner.Execute(ctx, f.nodeRef)).To(Succeed())
			Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_WAITING))
		}
		Expect(stepRuns(f.inspect(ctx), "implement")).To(HaveLen(5))
	})

	It("but the workflow's own revise still counts, so its loop parks at the limit", func() {
		f.script(append([]fake.Script{work()}, rounds(fine, unhappy, unhappy)...)...)
		runner := checked()
		Expect(runner.Execute(ctx, f.nodeRef)).To(Succeed())
		sendBack()

		Expect(runner.Execute(ctx, f.nodeRef)).To(Succeed())

		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_PARKED))
		Expect(stepRuns(f.inspect(ctx), "review")).To(HaveLen(3))
		Expect(used()).To(Equal(int64(2)), "the revise and the attempt that parked")
	})

	It("a step past the one the run is on gets its attempts back too", func() {
		// The review sent the work back, and the person stops the redo and
		// sends it back their own way: the review will judge that work, and
		// not the work it already refused.
		hold := fake.Script{Hold: true, Cancelled: fake.Terminal("stopped", nil, nil)}
		scripts := append([]fake.Script{work()}, rounds(unhappy)...)
		scripts = append(append(scripts, hold), rounds(unhappy, fine)...)
		f.script(scripts...)
		runner := checked(func(o *run.Options) { o.Interval = time.Second; o.Grace = 5 * time.Second })
		done := make(chan error, 1)
		go func() { done <- runner.Execute(ctx, f.nodeRef) }()
		Eventually(func() int {
			if f.runOf(ctx) == nil {
				return 0
			}
			return len(stepRuns(f.inspect(ctx), "implement"))
		}, time.Minute, 100*time.Millisecond).Should(Equal(2))
		Expect(f.cancelRun(ctx)).To(Succeed())
		Eventually(done, time.Minute).Should(Receive(BeNil()))
		rerun()

		Expect(runner.Execute(ctx, f.nodeRef)).To(Succeed())

		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_WAITING))
		Expect(stepRuns(f.inspect(ctx), "review")).To(HaveLen(3))
	})

	It("a run asking at the terminal hears of the rerun as well", func() {
		f.script(append([]fake.Script{work()}, rounds(fine, unhappy, fine)...)...)
		person := &secondThoughts{rerun: rerun}

		Expect(checked(func(o *run.Options) { o.Answers = person }).Execute(ctx, f.nodeRef)).To(Succeed())

		Expect(person.asked).To(Equal(2))
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_DONE))
		Expect(stepRuns(f.inspect(ctx), "review")).To(HaveLen(3))
	})
})

// secondThoughts is a person who sends the work back from another terminal
// while the first question is still on the screen, and says yes to both.
type secondThoughts struct {
	rerun func()
	asked int
}

// Answer approves, after the rerun the first time.
func (p *secondThoughts) Answer(context.Context, run.Ask) (bool, error) {
	p.asked++
	if p.asked == 1 {
		p.rerun()
	}
	return true, nil
}

// retriedReview is quick-fix with a review step whose retries and on_failure
// the spec chooses: the step that fails on its own account, with or without
// anywhere to send the work.
func (f *fixture) retriedReview(ctx context.Context, model string, retries int32, onFailure *millv1.OnFailure) string {
	GinkgoHelper()
	return f.variant(ctx, "retried-review", func(definition *millv1.Workflow) {
		review := reviewStep(stepOf(definition, "implement").GetSkill())
		review.OnFailure = onFailure
		review.Retries = retries
		review.Harness = map[string]*millv1.HarnessSettings{
			run.DefaultHarness: {Options: options(map[string]any{"model": model})},
		}
		insertAfter(definition, "clean-tree", review)
	})
}
