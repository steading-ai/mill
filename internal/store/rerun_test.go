package store_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/testsupport"
)

var _ = Describe("Rerun", Label(testsupport.DBLabel), func() {
	// Scenario: A parked run is rerun from the step it is parked on
	It("reruns from the step the run is parked on, a span of one", func(ctx SpecContext) {
		l := newLedger(ctx)
		run, workflow := l.runWithWorkflow(ctx, "mill#2")
		l.close(ctx, run.GetId(), "implement")
		l.close(ctx, run.GetId(), "simplify")
		failed := l.fail(ctx, run.GetId(), "commit")
		_, err := l.store.Park(ctx, l.lease, run.GetId(), "gate-1", millv1.ParkedReason_PARKED_REASON_RETRIES)
		Expect(err).NotTo(HaveOccurred())
		Expect(l.currentStep(ctx, run.GetId(), workflow)).To(Equal("commit"))

		result, err := l.store.Rerun(ctx, run.GetId(), "commit", "ivy", "the check had no PATH")

		Expect(err).NotTo(HaveOccurred())
		Expect(result.ThroughStep).To(Equal("commit"), "the span begins and ends on the step the run is on")
		Expect(result.Superseded).To(HaveLen(1))
		Expect(result.Superseded[0].GetId()).To(Equal(failed.GetId()))
		Expect(l.statusOf(ctx, failed.GetId())).To(Equal("superseded"))
		Expect(l.currentStep(ctx, run.GetId(), workflow)).To(Equal("commit"), "the run resumes at that step")
	}, SpecTimeout(time.Minute))

	It("reruns from an earlier step through the one the run is on", func(ctx SpecContext) {
		l := newLedger(ctx)
		run, workflow := l.runWithWorkflow(ctx, "mill#3")
		l.close(ctx, run.GetId(), "implement")
		simplified := l.close(ctx, run.GetId(), "simplify")
		failed := l.fail(ctx, run.GetId(), "commit")
		_, err := l.store.Park(ctx, l.lease, run.GetId(), "gate-1", millv1.ParkedReason_PARKED_REASON_RETRIES)
		Expect(err).NotTo(HaveOccurred())

		result, err := l.store.Rerun(ctx, run.GetId(), "simplify", "ivy", "")

		Expect(err).NotTo(HaveOccurred())
		Expect(result.ThroughStep).To(Equal("commit"))
		Expect(result.Superseded).To(HaveLen(2))
		Expect(result.Superseded[0].GetId()).To(Equal(simplified.GetId()))
		Expect(result.Superseded[1].GetId()).To(Equal(failed.GetId()))
		Expect(l.currentStep(ctx, run.GetId(), workflow)).To(Equal("simplify"))
	}, SpecTimeout(time.Minute))

	// Scenario: a run waiting on a gate is sent back
	It("takes the gate off a waiting run, so the redone gate step files its own", func(ctx SpecContext) {
		l := newLedger(ctx)
		run, workflow := l.runWithWorkflow(ctx, "mill#8")
		l.close(ctx, run.GetId(), "implement")
		asked := l.startKind(ctx, run.GetId(), "simplify", millv1.StepKind_STEP_KIND_GATE)
		_, err := l.store.MarkWaiting(ctx, l.lease, run.GetId(), "gate-1", asked.GetId())
		Expect(err).NotTo(HaveOccurred())

		result, err := l.store.Rerun(ctx, run.GetId(), "implement", "ivy", "not like this")

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Reopened).To(BeFalse(), "the run had not ended")
		Expect(result.Run.GetGateNodeId()).To(BeEmpty())
		Expect(result.Run.GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
		Expect(result.Run.GetWorkerRef()).To(Equal(run.GetWorkerRef()), "its workspace is still on that worker's host")
		Expect(l.currentStep(ctx, run.GetId(), workflow)).To(Equal("implement"))
	}, SpecTimeout(time.Minute))

	// Scenario: a worker claimed the run to read the answer and stopped
	// before it did
	It("takes the gate off a run stopped between the claim and the answer", func(ctx SpecContext) {
		l := newLedger(ctx)
		run, _ := l.runWithWorkflow(ctx, "mill#8")
		l.close(ctx, run.GetId(), "implement")
		asked := l.startKind(ctx, run.GetId(), "simplify", millv1.StepKind_STEP_KIND_GATE)
		_, err := l.store.MarkWaiting(ctx, l.lease, run.GetId(), "gate-1", asked.GetId())
		Expect(err).NotTo(HaveOccurred())
		_, err = l.store.SetLease(ctx, run.GetId(), "L2", "worker-2")
		Expect(err).NotTo(HaveOccurred())
		stopped, err := l.store.ReleaseLease(ctx, "L2", run.GetId())
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped.GetGateNodeId()).To(Equal("gate-1"))

		result, err := l.store.Rerun(ctx, run.GetId(), "implement", "ivy", "")

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Run.GetGateNodeId()).To(BeEmpty())
	}, SpecTimeout(time.Minute))

	// Scenario: a parked run keeps the breaker's gate, which is what the next
	// claim reads before it hands the parked step its attempts back
	It("leaves a parked run its gate", func(ctx SpecContext) {
		l := newLedger(ctx)
		run, _ := l.runWithWorkflow(ctx, "mill#8")
		l.fail(ctx, run.GetId(), "implement")
		_, err := l.store.Park(ctx, l.lease, run.GetId(), "gate-1", millv1.ParkedReason_PARKED_REASON_RETRIES)
		Expect(err).NotTo(HaveOccurred())

		result, err := l.store.Rerun(ctx, run.GetId(), "implement", "ivy", "")

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Run.GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_PARKED))
		Expect(result.Run.GetGateNodeId()).To(Equal("gate-1"))
	}, SpecTimeout(time.Minute))

	// Scenario: a worker claimed a parked run and stopped before it read the
	// breaker's gate
	It("takes the breaker's gate off a run stopped while holding it, so the run can park again", func(ctx SpecContext) {
		l := newLedger(ctx)
		run, _ := l.runWithWorkflow(ctx, "mill#8")
		l.fail(ctx, run.GetId(), "implement")
		_, err := l.store.Park(ctx, l.lease, run.GetId(), "gate-1", millv1.ParkedReason_PARKED_REASON_RETRIES)
		Expect(err).NotTo(HaveOccurred())
		_, err = l.store.SetLease(ctx, run.GetId(), "L2", "worker-2")
		Expect(err).NotTo(HaveOccurred())
		stopped, err := l.store.ReleaseLease(ctx, "L2", run.GetId())
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped.GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
		Expect(stopped.GetGateNodeId()).To(Equal("gate-1"))

		result, err := l.store.Rerun(ctx, run.GetId(), "implement", "ivy", "")

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Run.GetGateNodeId()).To(BeEmpty())
		l.lease = "L3"
		_, err = l.store.SetLease(ctx, run.GetId(), l.lease, "worker-3")
		Expect(err).NotTo(HaveOccurred())
		l.fail(ctx, run.GetId(), "implement")
		parked, err := l.store.Park(ctx, l.lease, run.GetId(), "gate-2", millv1.ParkedReason_PARKED_REASON_RETRIES)
		Expect(err).NotTo(HaveOccurred())
		Expect(parked.GetGateNodeId()).To(Equal("gate-2"))
	}, SpecTimeout(time.Minute))

	// Scenario: a failed run is reopened by a rerun
	It("reopens a failed run to stopped, which a claim can resume", func(ctx SpecContext) {
		l := newLedger(ctx)
		run, workflow := l.runWithWorkflow(ctx, "mill#65")
		l.close(ctx, run.GetId(), "implement")
		l.fail(ctx, run.GetId(), "simplify")
		_, err := l.store.Failed(ctx, l.lease, run.GetId(), "denied")
		Expect(err).NotTo(HaveOccurred())

		result, err := l.store.Rerun(ctx, run.GetId(), "simplify", "ivy", "the check had no PATH")

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Reopened).To(BeTrue())
		Expect(result.Run.GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
		Expect(result.Run.GetLeaseId()).To(BeEmpty())
		Expect(result.Run.GetWorkerRef()).To(Equal(run.GetWorkerRef()), "its workspace is still on that worker's host")
		Expect(l.currentStep(ctx, run.GetId(), workflow)).To(Equal("simplify"))
	}, SpecTimeout(time.Minute))

	// Scenario: a run already stopped (not failed) is rerun without a claim,
	// from a step earlier than the one it is sitting on
	It("reruns an already-stopped run from an earlier step, and the next claim starts there", func(ctx SpecContext) {
		l := newLedger(ctx)
		run, workflow := l.runWithWorkflow(ctx, "mill#94")
		implemented := l.close(ctx, run.GetId(), "implement")
		attempted := l.start(ctx, run.GetId(), "simplify")
		_, err := l.store.AbortOpenStepRuns(ctx, l.lease, run.GetId(), "cancelled")
		Expect(err).NotTo(HaveOccurred())
		_, err = l.store.ReleaseLease(ctx, l.lease, run.GetId())
		Expect(err).NotTo(HaveOccurred())
		stopped, err := l.store.GetRun(ctx, run.GetId())
		Expect(err).NotTo(HaveOccurred())
		Expect(stopped.GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))

		result, err := l.store.Rerun(ctx, run.GetId(), "implement", "ivy", "resume from the start")

		Expect(err).NotTo(HaveOccurred())
		Expect(result.Reopened).To(BeFalse(), "the run was already live; rerun only supersedes the span")
		Expect(result.Superseded).To(HaveLen(2))
		Expect(result.Superseded[0].GetId()).To(Equal(implemented.GetId()))
		Expect(result.Superseded[1].GetId()).To(Equal(attempted.GetId()))
		Expect(result.Run.GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_STOPPED))
		Expect(result.Run.GetLeaseId()).To(BeEmpty())
		Expect(l.currentStep(ctx, run.GetId(), workflow)).To(Equal("implement"), "the next claim resumes at the rerun step")
	}, SpecTimeout(time.Minute))
})
