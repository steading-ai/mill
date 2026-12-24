package run_test

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	connect "connectrpc.com/connect/v2"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"

	millv1 "github.com/steading-ai/mill/gen/mill/v1"
	"github.com/steading-ai/mill/internal/run"
	"github.com/steading-ai/mill/internal/testsupport"
	"github.com/steading-ai/mill/internal/workspace"
)

// Mill on an `agent` principal of its own (docs/domain-model.md §Principal).
// These are the specs that say the loop asks for nothing skift refuses one.
var _ = Describe("Mill as an agent principal", Label(testsupport.DBLabel), func() {
	var f *fixture
	var ctx context.Context

	BeforeEach(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)
		f = start(ctx)
		f.node(ctx, "one line change", "Change the README's first line.")
	})

	// refused asserts skift itself, not mill's own seam, turns away the
	// completion of a gate.
	refused := func(gate string) {
		GinkgoHelper()
		_, err := f.graph.ApplyPatch(ctx, &skiftv1.ApplyPatchRequest{
			RequestId: "spec-agent-answer-" + gate, Project: project,
			Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_CompleteNode{CompleteNode: &skiftv1.CompleteNodeOp{
				Node: gate, Result: &skiftv1.Result{Body: "approved"},
			}}}},
		})
		var answered *connect.Error
		Expect(errors.As(err, &answered)).To(BeTrue(), "%v", err)
		Expect(answered.Code()).To(Equal(connect.CodePermissionDenied), "%v", err)
	}

	asksToMerge := func() string {
		return f.variant(ctx, "asked-fix", func(definition *millv1.Workflow) {
			stepOf(definition, "merge").GetGate().Auto = "verdict.decision == approve"
		})
	}

	It("runs a node to done, then is refused completing a gate", func() {
		var gate string
		By("given a gate a person filed, on other work")
		res, err := f.graph.ApplyPatch(ctx, &skiftv1.ApplyPatchRequest{
			RequestId: "spec-gate", Project: project,
			Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_CreateNode{CreateNode: &skiftv1.CreateNodeOp{
				Title: "merge?", Body: "Approve the merge.", AssigneeKind: skiftv1.AssigneeKind_ASSIGNEE_KIND_USER,
			}}}},
		})
		Expect(err).NotTo(HaveOccurred())
		gate = res.GetNodes()[0].GetReference()
		f.skift.ActAsAgent(ctx)
		f.skift.SkipUnlessAgentsReportUsage(ctx, project)

		f.script(f.quickFixScripts()...)
		Expect(f.runner().Execute(ctx, f.nodeRef)).To(Succeed())

		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_DONE))
		Expect(f.statusOf(ctx, f.nodeRef)).To(Equal(skiftv1.Status_STATUS_DONE))
		refused(gate)
	})

	It("files a gate it cannot complete when a run cannot go on with its node", func() {
		f.skift.ActAsAgent(ctx)

		err := f.runner(func(o *run.Options) {
			o.Workspaces = func(context.Context, workspace.Spec, run.Repository) (run.Workspace, error) {
				return nil, workspace.ErrLostSandbox
			}
		}).Execute(ctx, f.nodeRef)

		Expect(err).To(MatchError(workspace.ErrLostSandbox))
		Expect(f.blockReasonOf(ctx, f.nodeRef)).To(HavePrefix("lost sandbox"))
		Expect(f.client.Explain(ctx, f.nodeRef)).NotTo(BeEmpty(), "the node left the ready set")
		refused(f.blockersOf(ctx, f.nodeRef)[0].GetReference())
	})

	It("does not record a gate answer given at its terminal", func() {
		workflow := asksToMerge()
		f.skift.ActAsAgent(ctx)
		f.skift.SkipUnlessAgentsReportUsage(ctx, project)
		f.script(f.quickFixScripts()...)
		person := &answerer{approve: true}

		Expect(f.runner(withAnswers(person), func(o *run.Options) {
			o.Workflow = workflow
		}).Execute(ctx, f.nodeRef)).To(Succeed())

		Expect(person.answered()).To(HaveLen(1))
		Expect(f.theGate(ctx).GetStatus()).To(Equal(skiftv1.Status_STATUS_OPEN))
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_WAITING))
		Expect(f.leaseOf(ctx).GetId()).To(BeEmpty(), "the lease was given back")

		By("and the person completes it from their own account, so the next claim finishes the run")
		f.skift.ActAsPerson(ctx)
		f.approveGate(ctx, f.theGate(ctx).GetReference())
		f.skift.ActAsAgent(ctx)
		Expect(f.runner(func(o *run.Options) { o.Workflow = workflow }).Execute(ctx, f.nodeRef)).To(Succeed())
		Expect(f.statusOf(ctx, f.nodeRef)).To(Equal(skiftv1.Status_STATUS_DONE))
	})

	It("records a denial on a node whose dropped gate a person unlinked", func() {
		workflow := asksToMerge()
		drive := func() error {
			return f.runner(func(o *run.Options) { o.Workflow = workflow }).Execute(ctx, f.nodeRef)
		}
		f.skift.ActAsAgent(ctx)
		f.skift.SkipUnlessAgentsReportUsage(ctx, project)
		f.script(f.quickFixScripts()...)
		Expect(drive()).To(Succeed())
		gate := f.theGate(ctx).GetReference()

		f.skift.ActAsPerson(ctx)
		f.drop(ctx, gate)
		_, err := f.graph.ApplyPatch(ctx, &skiftv1.ApplyPatchRequest{
			RequestId: "spec-unlink", Project: project,
			Ops: []*skiftv1.PatchOp{{Op: &skiftv1.PatchOp_RemoveEdge{RemoveEdge: &skiftv1.RemoveEdgeOp{
				From: gate, To: f.nodeRef, Kind: skiftv1.EdgeKind_EDGE_KIND_BLOCKS,
			}}}},
		})
		Expect(err).NotTo(HaveOccurred())
		f.skift.ActAsAgent(ctx)

		Expect(drive()).To(Succeed())
		Expect(f.comments(ctx)).To(ContainElement(ContainSubstring("Merge denied by a human")))
		Expect(f.statusOf(ctx, f.nodeRef)).To(Equal(skiftv1.Status_STATUS_OPEN))
		Expect(f.leaseOf(ctx).GetId()).To(BeEmpty())
		Expect(f.runOf(ctx).GetStatus()).To(Equal(millv1.RunStatus_RUN_STATUS_FAILED))
	})
})
