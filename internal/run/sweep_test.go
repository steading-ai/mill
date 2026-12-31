package run_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/forge"
	"github.com/steading-ai/mill/internal/harness/fake"
	"github.com/steading-ai/mill/internal/run"
	"github.com/steading-ai/mill/internal/testsupport"
	"github.com/steading-ai/mill/internal/workspace/machine"
)

// docs/ledger.md §Sweep: the ledger reconciled against skift. A run whose
// node was closed underneath it — dropped, or completed by someone else —
// is never claimed again, so nothing inside a claim can end it; the sweep
// does, and gives back what the run held.

var _ = Describe("The stranded-run sweep", Label(testsupport.DBLabel), func() {
	var f *fixture
	var ctx context.Context

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)
		f = start(ctx)
		f.node(ctx, "one line change", "Change the README's first line.")
	})

	const interval = time.Second
	quick := func(o *run.Options) {
		o.TTL = 3 * interval
		o.Interval = interval
		o.Grace = 5 * time.Second
	}
	// aged is a clock a lease TTL and more past every write the spec made,
	// so the sweep's age guard — a run touched inside one TTL is left for
	// its process — does not stand between the spec and the sweep.
	aged := func(o *run.Options) {
		o.Now = func() time.Time { return time.Now().Add(time.Hour) }
	}
	sweep := func(options ...func(*run.Options)) machine.Report {
		GinkgoHelper()
		report, err := f.runner(append([]func(*run.Options){quick, aged}, options...)...).Sweep(ctx, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		return report
	}
	stranded := func(report machine.Report) []machine.Finding {
		return report.Of(run.FindingStranded)
	}
	lastPass := func() string {
		GinkgoHelper()
		var findings string
		Expect(f.db.QueryRow(ctx, `SELECT findings::text FROM reconciliations ORDER BY id DESC LIMIT 1`).
			Scan(&findings)).To(Succeed())
		return findings
	}

	// atStepTwo drives the node until its second step's session is in
	// flight, then cancels: the run is `stopped` at step 2 with its lease
	// released, exactly as a worker that was stopped there leaves it — and
	// with no live lease, skift admits a drop.
	atStepTwo := func() {
		GinkgoHelper()
		f.script(
			fake.Script{Terminal: fake.Terminal("context gathered", nil, usage(10)), Do: f.commits},
			fake.Script{Hold: true, Cancelled: fake.Terminal("stopped", nil, nil)},
		)
		runner := f.runner(quick)
		done := make(chan error, 1)
		go func() { done <- runner.Execute(ctx, f.nodeRef) }()
		Eventually(func() string { return f.runningStep(ctx, f.nodeRef) }, 30*time.Second, 100*time.Millisecond).
			Should(Equal("implement"), "the second step's session is in flight")
		Expect(f.cancelRun(ctx)).To(Succeed())
		Eventually(done, interval+10*time.Second).Should(Receive(BeNil()))
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
	}

	// parked drives the node into the circuit breaker: `implement` names no
	// on_failure, so its first failure files a park gate and releases.
	parked := func() {
		GinkgoHelper()
		f.script(ok("context gathered, then stuck"), failed("I cannot make sense of this"))
		Expect(f.runner().Execute(ctx, f.nodeRef)).To(Succeed())
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_PARKED))
	}

	// Scenario: A running run whose node was dropped after its lease was released fails
	//   Given a run at step 2 whose lease was released
	//   And its node dropped
	//   When the worker sweeps
	//   Then the run is failed with the drop as the reason, its workspace destroyed and its branch closed
	It("A running run whose node was dropped after its lease was released fails", func() {
		By("given a run at step 2 whose lease was released, and its node dropped")
		atStepTwo()
		first := f.runOf(ctx)
		f.drop(ctx, f.nodeRef)
		Expect(f.statusOf(ctx, f.nodeRef)).To(Equal(skiftv1.Status_STATUS_DROPPED))

		By("when the worker sweeps")
		report := sweep()

		By("then the run is failed with the drop as the reason")
		after := f.inspectRun(ctx, first.GetId()).GetSummary()
		Expect(after.GetRun().GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
		Expect(f.failReason(ctx)).To(HavePrefix("node dropped underneath the run"))
		Expect(f.openStepRun(ctx)).To(BeNil(), "no attempt is left open")

		By("and its workspace is destroyed and its branch closed on the forge")
		Expect(after.GetWorkspace().GetState()).To(Equal(millv1.WorkspaceState_WORKSPACE_STATE_DESTROYED))
		Expect(f.forge.branchesDeleted()).To(ContainElement(first.GetBranch()))
		Expect(f.forge.closingComments()).To(HaveLen(1))
		Expect(f.forge.closingComments()[0]).To(ContainSubstring("node dropped underneath the run"))

		By("and the pass records a stranded finding")
		Expect(stranded(report)).To(HaveLen(1))
		Expect(stranded(report)[0].Name).To(Equal(first.GetId()))
		Expect(stranded(report)[0].Action).To(Equal("failed"))
		Expect(stranded(report)[0].Detail).To(ContainSubstring("the ledger's step was implement"))
		Expect(lastPass()).To(ContainSubstring(`"kind": "stranded"`))
	})

	// Scenario: A selecting run whose node was dropped fails with nothing to close on the forge
	//   Given a run that never chose a workflow, holding no lease
	//   And its node dropped
	//   When the worker sweeps
	//   Then the run is failed and the forge is not touched
	It("A selecting run whose node was dropped fails with nothing to close on the forge", func() {
		By("given a run that never chose a workflow, and its node dropped")
		first := f.selectingRun(ctx, f.worker)
		f.drop(ctx, f.nodeRef)

		By("when the worker sweeps")
		report := sweep()

		By("then the run is failed and the forge is not touched")
		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
		Expect(f.failReason(ctx)).To(HavePrefix("node dropped underneath the run"))
		Expect(f.forge.branchesDeleted()).To(BeEmpty())
		Expect(f.forge.closingComments()).To(BeEmpty())
		Expect(stranded(report)).To(HaveLen(1))
		Expect(stranded(report)[0].Detail).To(ContainSubstring("(selecting)"))
	})

	// Scenario: A run whose branch the forge will not be asked about waits for a sweep that can close it
	//   Given a run at step 2 whose lease was released, and its node dropped
	//   When a sweep with no forge credential runs
	//   Then the run is still stopped and the pass records a failure finding
	//   And a later sweep with a credential fails the run and closes its branch
	It("A run whose branch the forge will not be asked about waits for a sweep that can close it", func() {
		atStepTwo()
		first := f.runOf(ctx)
		f.drop(ctx, f.nodeRef)
		status := func() millv1.RunStatus {
			return f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()
		}

		By("when a sweep with no forge credential runs, the run is left for the next one")
		report := sweep(func(o *run.Options) {
			o.Repositories = func(context.Context, *skiftv1.Project) (run.Repository, error) {
				return run.Repository{Forge: refusingForge{f.forge}, Origin: f.origin}, nil
			}
		})
		Expect(status()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
		Expect(stranded(report)).To(BeEmpty())
		Expect(report.Of(machine.FindingFailure)).To(HaveLen(1))
		Expect(report.Of(machine.FindingFailure)[0].Detail).To(ContainSubstring("no credential for this repository"))

		By("and a later sweep with a credential fails it and closes its branch")
		Expect(stranded(sweep())).To(HaveLen(1))
		Expect(status()).To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
		Expect(f.forge.branchesDeleted()).To(ContainElement(first.GetBranch()))
	})

	// Scenario: A parked run whose node was dropped fails
	//   Given a run parked with its gate unanswered
	//   And its node dropped
	//   When the worker sweeps
	//   Then the run is failed at the step it was parked on
	It("A parked run whose node was dropped fails", func() {
		By("given a parked run, and its node dropped")
		parked()
		first := f.runOf(ctx)
		f.drop(ctx, f.nodeRef)

		By("when the worker sweeps")
		report := sweep()

		By("then the run is failed at the step it was parked on")
		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
		Expect(stranded(report)).To(HaveLen(1))
		Expect(stranded(report)[0].Detail).To(ContainSubstring("the ledger's step was implement"))
	})

	// Scenario: A parked run whose node is open and blocked by its gate survives the sweep
	//   Given a run parked with its gate unanswered
	//   When the worker sweeps
	//   Then the run is still parked and its workspace retained
	It("A parked run whose node is open and blocked by its gate survives the sweep", func() {
		By("given a run parked with its gate unanswered")
		parked()
		first := f.runOf(ctx)

		By("when the worker sweeps")
		report := sweep()

		By("then the run is still parked and its workspace retained")
		after := f.inspectRun(ctx, first.GetId()).GetSummary()
		Expect(after.GetRun().GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_PARKED))
		Expect(after.GetWorkspace().GetState()).NotTo(Equal(millv1.WorkspaceState_WORKSPACE_STATE_DESTROYED))
		Expect(report.Findings).To(BeEmpty())
		Expect(f.forge.branchesDeleted()).To(BeEmpty())
	})

	// Scenario: A node completed by a person underneath a run fails the run
	//   Given a run at step 2 whose lease was released
	//   And its node completed by a person
	//   When the worker sweeps
	//   Then the run is failed as completed outside the run
	It("A node completed by a person underneath a run fails the run", func() {
		By("given a run at step 2 whose lease was released, and its node completed by a person")
		atStepTwo()
		first := f.runOf(ctx)
		f.complete(ctx, f.nodeRef)

		By("when the worker sweeps")
		report := sweep()

		By("then the run is failed as completed outside the run")
		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
		Expect(f.failReason(ctx)).To(HavePrefix("node completed outside the run"))
		Expect(stranded(report)).To(HaveLen(1))
		Expect(stranded(report)[0].Action).To(Equal("failed"))
	})

	// parkedAtMerge drives the node through its pull request and into the
	// circuit breaker at the merge, which red checks keep refusing.
	parkedAtMerge := func() {
		GinkgoHelper()
		f.forge.checksAt = forge.Failed
		f.script(f.quickFixScripts()...)
		Expect(f.runner().Execute(ctx, f.nodeRef)).To(Succeed())
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_PARKED))
		Expect(evidenceOf(f.inspect(ctx), "pr").GetUrl()).To(Equal(f.forge.pr.URL))
	}

	// Scenario: A run whose pull request merged outside it is done
	//   Given a run parked at its merge, whose pull request a person merged
	//   And its node dropped
	//   When the worker sweeps
	//   Then the run is done, its workspace destroyed, and its branch and pull request left alone
	It("A run whose pull request merged outside it is done", func() {
		By("given a run parked at its merge, whose pull request a person merged, and its node dropped")
		parkedAtMerge()
		first := f.runOf(ctx)
		f.forge.pr.State = "merged"
		f.drop(ctx, f.nodeRef)

		By("when the worker sweeps")
		report := sweep()

		By("then the run is done and its workspace destroyed")
		after := f.inspectRun(ctx, first.GetId()).GetSummary()
		Expect(after.GetRun().GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_DONE))
		Expect(after.GetRun().GetCompleteRequestId()).To(BeEmpty(), "the mill did not complete the node")
		Expect(after.GetWorkspace().GetState()).To(Equal(millv1.WorkspaceState_WORKSPACE_STATE_DESTROYED))
		Expect(stranded(report)).To(HaveLen(1))
		Expect(stranded(report)[0].Action).To(Equal("done"))

		By("and its branch and pull request are left alone")
		Expect(f.forge.branchesDeleted()).To(BeEmpty())
		Expect(f.forge.closingComments()).To(BeEmpty())
	})

	// onTheBranch is another pull request from the run's branch, which the
	// forge answers with when it is asked about the branch.
	onTheBranch := func(number int, state string) forge.PullRequest {
		pr := f.forge.pr
		pr.Number, pr.State = number, state
		pr.URL = fmt.Sprintf("https://forge.test/mill/merge_requests/%d", number)
		return pr
	}

	// Scenario: A later pull request from the branch of a merged one is left alone
	//   Given a run parked at its merge, whose pull request a person merged
	//   And a pull request a person opened since from the same branch
	//   And its node dropped
	//   When the worker sweeps
	//   Then the run is done, and the later pull request and the branch are left alone
	It("A later pull request from the branch of a merged one is left alone", func() {
		parkedAtMerge()
		first := f.runOf(ctx)
		f.forge.pr.State = "merged"
		f.forge.newest = onTheBranch(2, "open")
		f.drop(ctx, f.nodeRef)

		report := sweep()

		Expect(f.forge.closed).To(BeEmpty(), "the later pull request is a person's")
		Expect(f.forge.branchesDeleted()).To(BeEmpty())
		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_DONE))
		Expect(stranded(report)).To(HaveLen(1))
		Expect(stranded(report)[0].Action).To(Equal("done"))
	})

	// Scenario: An older pull request touched since does not hide the merged one
	//   Given a run parked at its merge, whose pull request a person merged
	//   And an older closed pull request from the same branch, touched since
	//   And its node dropped
	//   When the worker sweeps
	//   Then the run is done and the branch is left alone
	It("An older pull request touched since does not hide the merged one", func() {
		parkedAtMerge()
		first := f.runOf(ctx)
		f.forge.pr.State = "merged"
		f.forge.newest = onTheBranch(99, "closed")
		f.drop(ctx, f.nodeRef)

		sweep()

		Expect(f.forge.branchesDeleted()).To(BeEmpty())
		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_DONE))
	})

	// Scenario: A merged pull request the run did not open does not make it done
	//   Given a run parked at its merge, whose own pull request was closed
	//   And a merged pull request from the same branch that is another generation's
	//   And its node dropped
	//   When the worker sweeps
	//   Then the run is failed with the drop as the reason
	It("A merged pull request the run did not open does not make it done", func() {
		parkedAtMerge()
		first := f.runOf(ctx)
		f.forge.pr.State = "closed"
		f.forge.newest = onTheBranch(99, "merged")
		f.drop(ctx, f.nodeRef)

		sweep()

		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
		Expect(f.failReason(ctx)).To(HavePrefix("node dropped underneath the run"))
	})

	// Scenario: A pull request number that is another branch's decides nothing
	//   Given a run parked at its merge whose node was dropped
	//   And a project since pointed at a repository where that number is another branch's merged pull request
	//   When the worker sweeps
	//   Then the run is still parked and the pass records a failure finding
	It("A pull request number that is another branch's decides nothing", func() {
		parkedAtMerge()
		first := f.runOf(ctx)
		f.forge.pr.State = "merged"
		f.forge.pr.Branch = "someone/else"
		f.drop(ctx, f.nodeRef)

		report := sweep()

		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_PARKED))
		Expect(report.Of(machine.FindingFailure)).To(HaveLen(1))
		Expect(f.forge.branchesDeleted()).To(BeEmpty())
	})

	// Scenario: A forge that cannot say whether the pull request merged leaves the run for the next sweep
	//   Given a run parked at its merge whose node was dropped
	//   And a forge that cannot be asked
	//   When the worker sweeps
	//   Then the run is still parked and the pass records a failure finding
	It("A forge that cannot say whether the pull request merged leaves the run for the next sweep", func() {
		parkedAtMerge()
		first := f.runOf(ctx)
		f.drop(ctx, f.nodeRef)
		f.forge.prErr = errors.New("the forge is down")

		report := sweep()

		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_PARKED))
		Expect(stranded(report)).To(BeEmpty())
		Expect(report.Of(machine.FindingFailure)).To(HaveLen(1))
		Expect(report.Of(machine.FindingFailure)[0].Detail).To(ContainSubstring("the forge is down"))
	})

	Describe("A run a person sent back", func() {
		// waiting drives the node to a merge gate no policy closes.
		waiting := func() {
			GinkgoHelper()
			workflow := f.variant(ctx, "asked-fix", func(definition *millv1.Workflow) {
				stepOf(definition, "merge").GetGate().Auto = "false"
			})
			f.script(f.quickFixScripts()...)
			Expect(f.runner(func(o *run.Options) { o.Workflow = workflow }).Execute(ctx, f.nodeRef)).To(Succeed())
			Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_WAITING))
		}
		sentBack := func() {
			GinkgoHelper()
			res, err := f.store.Rerun(ctx, connect.NewRequest(&millv1.RerunRequest{
				RunId: f.runOf(ctx).GetId(), FromStep: "implement", Reason: "not like this",
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Msg.GetRun().GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
		}

		// Scenario: The person gives up on the work they sent back
		//   Given a run sent back from its merge gate, and its node dropped
		//   When the worker sweeps
		//   Then the run is failed and its workspace destroyed
		It("is failed once its node is dropped", func() {
			waiting()
			first := f.runOf(ctx)
			sentBack()
			f.drop(ctx, f.nodeRef)

			report := sweep()

			after := f.inspectRun(ctx, first.GetId()).GetSummary()
			Expect(after.GetRun().GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
			Expect(after.GetWorkspace().GetState()).To(Equal(millv1.WorkspaceState_WORKSPACE_STATE_DESTROYED))
			Expect(stranded(report)).To(HaveLen(1))
			Expect(stranded(report)[0].Name).To(Equal(first.GetId()))
		})

		// Scenario: The person merges it by hand after all (ADR-020)
		//   Given a run sent back from its merge gate
		//   And its pull request merged and its node completed by a person
		//   When the worker sweeps
		//   Then the run is done and its workspace destroyed
		It("is done once its pull request is merged by hand", func() {
			waiting()
			first := f.runOf(ctx)
			sentBack()
			f.forge.pr.State = "merged"
			f.approveGate(ctx, f.theGate(ctx).GetReference())
			f.complete(ctx, f.nodeRef)

			report := sweep()

			after := f.inspectRun(ctx, first.GetId()).GetSummary()
			Expect(after.GetRun().GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_DONE))
			Expect(after.GetWorkspace().GetState()).To(Equal(millv1.WorkspaceState_WORKSPACE_STATE_DESTROYED))
			Expect(stranded(report)).To(HaveLen(1))
			Expect(stranded(report)[0].Action).To(Equal("done"))
		})

		// Scenario: A failed run is reopened on a node that is already closed
		//   Given a run failed because its node was dropped, reopened by a rerun
		//   When the worker sweeps
		//   Then the run is failed again rather than left stopped
		It("is failed again when the rerun reopened it on a closed node", func() {
			waiting()
			first := f.runOf(ctx)
			f.drop(ctx, f.nodeRef)
			sweep()
			Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
				To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
			sentBack()

			report := sweep()

			Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
				To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
			Expect(stranded(report)).To(HaveLen(1))
		})

		// Scenario: A person is still deciding
		//   Given a run sent back from its merge gate, whose old gate is open
		//   When the worker sweeps
		//   Then the run is still stopped
		It("is left alone while its node is open", func() {
			waiting()
			sentBack()

			report := sweep()

			Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
			Expect(report.Findings).To(BeEmpty())
		})
	})

	// Scenario: A completion the store missed is caught up
	//   Given a run whose completing patch landed and whose store write did not
	//   When the worker sweeps
	//   Then the run is marked done and nothing is closed on the forge
	It("A completion the store missed is caught up", func() {
		By("given a run whose completing patch landed and whose store write did not")
		atStepTwo()
		first := f.runOf(ctx)
		// atStepTwo leaves the run stopped, lease cleared: a worker takes it
		// over first, exactly as claiming the node again would, before
		// minting the complete-request-id its patch carries.
		const lease = "spec-lease-complete"
		_, err := f.store.SetLease(ctx, connect.NewRequest(&millv1.SetLeaseRequest{
			LeaseId: lease, RunId: first.GetId(), WorkerRef: f.worker,
		}))
		Expect(err).NotTo(HaveOccurred())
		_, err = f.store.SetCompleteRequestId(ctx, connect.NewRequest(&millv1.SetCompleteRequestIdRequest{
			LeaseId: lease, RunId: first.GetId(), RequestId: "mill-" + first.GetId() + "-complete-1",
		}))
		Expect(err).NotTo(HaveOccurred())
		f.complete(ctx, f.nodeRef)

		By("when the worker sweeps")
		report := sweep()

		By("then the run is marked done and nothing is closed on the forge")
		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_DONE))
		Expect(stranded(report)).To(HaveLen(1))
		Expect(stranded(report)[0].Action).To(Equal("done"))
		Expect(f.forge.branchesDeleted()).To(BeEmpty())
		Expect(f.forge.closingComments()).To(BeEmpty())
	})

	// Scenario: A run another worker holds is not this worker's to sweep
	//   Given a stranded run recorded under another worker
	//   When this worker sweeps
	//   Then the run is untouched
	It("A run another worker holds is not this worker's to sweep", func() {
		first := f.selectingRun(ctx, "other@elsewhere")
		f.drop(ctx, f.nodeRef)

		report := sweep()

		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_SELECTING))
		Expect(report.Findings).To(BeEmpty())
	})

	// Scenario: A run touched inside one lease TTL is left for its process
	//   Given a stranded run written to moments ago
	//   When the worker sweeps under its ordinary clock
	//   Then the run is untouched until a TTL has passed
	It("A run touched inside one lease TTL is left for its process", func() {
		first := f.selectingRun(ctx, f.worker)
		f.drop(ctx, f.nodeRef)

		report, err := f.runner(func(o *run.Options) { o.TTL = time.Hour }).Sweep(ctx, nil, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_SELECTING))
		Expect(report.Findings).To(BeEmpty())
	})

	// Scenario: A run this process is driving is never swept
	//   Given a stranded run whose node this process reports it is driving
	//   When the worker sweeps
	//   Then the run is untouched
	It("A run this process is driving is never swept", func() {
		first := f.selectingRun(ctx, f.worker)
		f.drop(ctx, f.nodeRef)

		report, err := f.runner(quick, aged).Sweep(ctx, func(nodeID string) bool { return nodeID == first.GetNodeId() }, nil)
		Expect(err).NotTo(HaveOccurred())

		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_SELECTING))
		Expect(report.Findings).To(BeEmpty())
	})

	// Scenario: A node skift cannot read is a failure finding, not a stop
	//   Given a live run on a node skift does not know beside a stranded one
	//   When the worker sweeps
	//   Then the unreadable one is a failure finding and the stranded one is still failed
	It("A node skift cannot read is a failure finding, not a stop", func() {
		By("given a live run on a node skift does not know, beside a stranded one")
		res, err := f.store.CreateRun(ctx, connect.NewRequest(&millv1.CreateRunRequest{
			NodeId: "01SPECNOWHERE00000000000000", NodeRef: project + "#404", ContextId: "nowhere",
			Generation: 1, WorkerRef: f.worker, Branch: "mill/nowhere",
		}))
		Expect(err).NotTo(HaveOccurred())
		nowhere := res.Msg.GetRun()
		stray := f.selectingRun(ctx, f.worker)
		f.drop(ctx, f.nodeRef)

		By("when the worker sweeps")
		report := sweep()

		By("then the unreadable one is a failure finding and the stranded one is still failed")
		Expect(report.Of(machine.FindingFailure)).To(HaveLen(1))
		Expect(report.Of(machine.FindingFailure)[0].Name).To(Equal(nowhere.GetId()))
		Expect(f.inspectRun(ctx, nowhere.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_SELECTING))
		Expect(f.inspectRun(ctx, stray.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
	})

	// Scenario: mill run on a dropped node resolves its run instead of claiming
	//   Given a run at step 2 whose node was dropped
	//   When mill run is invoked for the node
	//   Then the run is failed and no lease is taken
	It("mill run on a dropped node resolves its run instead of claiming", func() {
		atStepTwo()
		first := f.runOf(ctx)
		f.drop(ctx, f.nodeRef)

		Expect(f.runner(quick).Execute(ctx, f.nodeRef)).To(Succeed())

		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
		Expect(f.failReason(ctx)).To(HavePrefix("node dropped underneath the run"))
		Expect(f.leaseOf(ctx)).To(BeNil(), "no lease was taken")
	})

	// Scenario: A running run whose node reads open and unclaimed is stopped
	//   Given a run left running under a lease skift no longer shows a claim for
	//   When the worker sweeps
	//   Then the run's open attempt is aborted, its lease given back, and a stopped finding recorded
	It("A running run whose node reads open and unclaimed is stopped", func() {
		By("given a run left running under a lease skift no longer shows a claim for")
		// The node made in BeforeEach is open and unclaimed from the start:
		// nothing here ever claims it in skift. The store-side run is built
		// directly, the way reclaim_test.go's fixtures do, to reach `running`
		// with a lease that has no matching claim at all — exactly the shape
		// a worker that vanished without a heartbeat to fence leaves behind.
		node, err := f.client.Node(ctx, f.nodeRef)
		Expect(err).NotTo(HaveOccurred())
		Expect(node.GetClaimed()).To(BeFalse())
		const lease = "spec-lease-unclaimed"
		created, err := f.store.CreateRun(ctx, connect.NewRequest(&millv1.CreateRunRequest{
			LeaseId: lease, NodeId: node.GetId(), NodeRef: f.nodeRef, ContextId: "spec-ctx",
			WorkerRef: f.worker, Branch: "mill/unclaimed",
		}))
		Expect(err).NotTo(HaveOccurred())
		runID := created.Msg.GetRun().GetId()
		_, err = f.store.SetLease(ctx, connect.NewRequest(&millv1.SetLeaseRequest{
			LeaseId: lease, RunId: runID, WorkerRef: f.worker,
		}))
		Expect(err).NotTo(HaveOccurred())
		_, err = f.store.StartStepRun(ctx, connect.NewRequest(&millv1.StartStepRunRequest{
			LeaseId: lease, RunId: runID, StepName: "implement",
			Kind: millv1.StepKind_STEP_KIND_SKILL, WorkerRef: f.worker,
		}))
		Expect(err).NotTo(HaveOccurred())

		By("when the worker sweeps")
		report := sweep()

		By("then the run's open attempt is aborted, its lease given back, and a stopped finding recorded")
		after := f.runOf(ctx)
		Expect(after.GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
		Expect(after.GetLeaseId()).To(BeEmpty())
		Expect(f.openStepRun(ctx)).To(BeNil(), "no attempt is left open")
		stopped := report.Of(run.FindingStopped)
		Expect(stopped).To(HaveLen(1))
		Expect(stopped[0].Name).To(Equal(runID))
	})

	// Scenario: mill restart refuses a node that is not open
	//   Given a node that was dropped
	//   When mill restart is invoked for it
	//   Then it is refused as not open and no generation is created
	It("mill restart refuses a node that is not open", func() {
		first := f.selectingRun(ctx, f.worker)
		f.drop(ctx, f.nodeRef)

		_, err := f.runner().Restart(ctx, f.nodeRef, "restart")

		Expect(err).To(MatchError(run.ErrRefused))
		Expect(err.Error()).To(ContainSubstring("not open"))
		Expect(f.inspectRun(ctx, first.GetId()).GetSummary().GetRun().GetStatus()).
			To(Equal(millv1.RunStatus_RUN_STATUS_SELECTING), "nothing was abandoned")
	})
})
